// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build envtest

package operator_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/operator"
	"github.com/thebluefowl/ployd/internal/operator/workload"
	"github.com/thebluefowl/ployd/internal/teamquota"
)

// WP-18 d: team namespaces.

// seedTeam writes what ployd-api writes for a new team: the row and its
// outbox row (kind "team").
func seedTeam(t *testing.T, slug string, quota map[string]any) db.Team {
	t.Helper()
	ctx := context.Background()
	var team db.Team
	err := store.WithTx(ctx, func(r *db.Repos) error {
		var err error
		if team, err = r.Teams.Create(ctx, db.Team{Slug: slug, Name: slug, Quota: quota}); err != nil {
			return err
		}
		_, err = r.Outbox.Enqueue(ctx, "team", team.ID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return team
}

func getQuota(ns string) (*corev1.ResourceQuota, error) {
	var q corev1.ResourceQuota
	err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: operator.TeamQuotaName}, &q)
	return &q, err
}

func hardIs(q *corev1.ResourceQuota, name corev1.ResourceName, want string) error {
	got, ok := q.Spec.Hard[name]
	if !ok || got.Cmp(resource.MustParse(want)) != 0 {
		return fmt.Errorf("%s = %v (want %s); hard %v", name, got.String(), want, q.Spec.Hard)
	}
	return nil
}

// quotaReady plays the ResourceQuota controller (envtest runs none): until
// it reports usage, quota admission refuses every pod in the namespace.
func quotaReady(t *testing.T, ns string) {
	t.Helper()
	eventually(t, "the team quota in "+ns, func() error {
		q, err := getQuota(ns)
		if err != nil {
			return err
		}
		q.Status.Hard = q.Spec.Hard.DeepCopy()
		q.Status.Used = corev1.ResourceList{}
		for k := range q.Spec.Hard {
			q.Status.Used[k] = resource.MustParse("0")
		}
		return k8sClient.Status().Update(context.Background(), q)
	})
}

// restrictedPod is a pod as the operator renders app pods (workload
// RestrictedPod/RestrictedContainer), with no resources: the LimitRange
// gives it the team's defaults.
func restrictedPod(ns, name string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: corev1.PodSpec{SecurityContext: workload.RestrictedPod(),
			Containers: []corev1.Container{{Name: "app", Image: image(9), SecurityContext: workload.RestrictedContainer()}}}}
}

// A team gets ployd-t-<slug> with PodSecurity "restricted" enforced, a
// ResourceQuota and a LimitRange from the built-in defaults, then the
// install's, then its own, and the WP-13 NetworkPolicies scoped to it;
// objects deleted by hand come back; a deleted team's namespace goes.
func TestTeamNamespace(t *testing.T) {
	ctx := context.Background()
	team := seedTeam(t, "quota-a", nil)
	ns := team.Namespace
	if ns != "ployd-t-quota-a" {
		t.Fatalf("namespace %q", ns)
	}
	eventually(t, "the team namespace", func() error {
		var n corev1.Namespace
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: ns}, &n); err != nil {
			return err
		}
		for k, v := range map[string]string{
			"pod-security.kubernetes.io/enforce": "restricted", "pod-security.kubernetes.io/enforce-version": "latest",
			"pod-security.kubernetes.io/warn": "restricted", "pod-security.kubernetes.io/audit": "restricted",
			v1alpha1.LabelTeam: team.ID, v1alpha1.LabelManagedBy: v1alpha1.ManagedByValue,
		} {
			if n.Labels[k] != v {
				return fmt.Errorf("label %s = %q (want %q)", k, n.Labels[k], v)
			}
		}
		return nil
	})
	eventually(t, "the built-in quota", func() error {
		q, err := getQuota(ns)
		if err != nil {
			return err
		}
		b := teamquota.Builtin
		for name, want := range map[corev1.ResourceName]string{
			corev1.ResourceRequestsCPU: b.CPU, corev1.ResourceRequestsMemory: b.Memory, corev1.ResourceLimitsMemory: b.Memory,
			corev1.ResourceRequestsStorage: b.Storage, corev1.ResourcePods: fmt.Sprint(b.Pods),
		} {
			if err := hardIs(q, name, want); err != nil {
				return err
			}
		}
		if _, ok := q.Spec.Hard[corev1.ResourceLimitsCPU]; ok {
			return fmt.Errorf("limits.cpu is set: %v", q.Spec.Hard)
		}
		return nil
	})
	var lr corev1.LimitRange
	eventually(t, "the LimitRange", func() error {
		return k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: operator.TeamLimitRangeName}, &lr)
	})
	if len(lr.Spec.Limits) != 1 || lr.Spec.Limits[0].Type != corev1.LimitTypeContainer ||
		lr.Spec.Limits[0].DefaultRequest.Cpu().String() != "100m" || lr.Spec.Limits[0].Default.Memory().String() != "512Mi" {
		t.Fatalf("LimitRange %+v", lr.Spec)
	}
	eventually(t, "the team's NetworkPolicies", func() error {
		var nps networkingv1.NetworkPolicyList
		if err := k8sClient.List(ctx, &nps, client.InNamespace(ns)); err != nil {
			return err
		}
		names := map[string]string{}
		for _, np := range nps.Items {
			names[np.Name] = np.Labels[v1alpha1.LabelTeam]
		}
		if names[workload.PolicyDefaultDeny] != team.ID || names[workload.PolicyAllow] != team.ID {
			return fmt.Errorf("policies %v", names)
		}
		return nil
	})

	// The install default (PloydConfig spec.teamQuota) changes every team.
	setInstallQuota(t, &v1alpha1.TeamQuotaSpec{CPU: "3", DefaultCPURequest: "50m"})
	eventually(t, "the install quota", func() error {
		q, err := getQuota(ns)
		if err != nil {
			return err
		}
		return hardIs(q, corev1.ResourceRequestsCPU, "3")
	})
	// The team's own overrides win (PUT /teams/{team}/quota writes them
	// and a "team" outbox row).
	err := store.WithTx(ctx, func(r *db.Repos) error {
		team.Quota = map[string]any{"memory": "2Gi", "pods": 7}
		if _, err := r.Teams.Update(ctx, team); err != nil {
			return err
		}
		_, err := r.Outbox.Enqueue(ctx, "team", team.ID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the team's quota", func() error {
		q, err := getQuota(ns)
		if err != nil {
			return err
		}
		for name, want := range map[corev1.ResourceName]string{corev1.ResourceRequestsCPU: "3",
			corev1.ResourceRequestsMemory: "2Gi", corev1.ResourceLimitsMemory: "2Gi", corev1.ResourcePods: "7"} {
			if err := hardIs(q, name, want); err != nil {
				return err
			}
		}
		return nil
	})

	// PodSecurity "restricted" is enforced: a plain pod is refused, a pod
	// shaped like the operator's app pods is admitted and gets the
	// LimitRange defaults.
	quotaReady(t, ns)
	plain := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "plain"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: image(9)}}}}
	if err := k8sClient.Create(ctx, plain); err == nil || !strings.Contains(err.Error(), "PodSecurity") {
		t.Fatalf("a non-restricted pod: %v (want a PodSecurity refusal)", err)
	}
	ok := restrictedPod(ns, "restricted")
	if err := k8sClient.Create(ctx, ok); err != nil {
		t.Fatalf("a restricted pod is refused: %v", err)
	}
	if got := ok.Spec.Containers[0].Resources.Requests.Cpu().String(); got != "50m" {
		t.Fatalf("defaulted cpu request %s (want the install's 50m)", got)
	}

	// Deleted by hand: put back.
	if err := k8sClient.Delete(ctx, &lr); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the LimitRange to come back", func() error {
		return k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: operator.TeamLimitRangeName}, &corev1.LimitRange{})
	})

	// A deleted team loses its namespace (envtest runs no namespace
	// controller: deleting is enough).
	err = store.WithTx(ctx, func(r *db.Repos) error {
		if err := r.Teams.Delete(ctx, team.ID); err != nil {
			return err
		}
		_, err := r.Outbox.Enqueue(ctx, "team", team.ID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the namespace to be deleted", func() error {
		var n corev1.Namespace
		err := k8sClient.Get(ctx, types.NamespacedName{Name: ns}, &n)
		if apierrors.IsNotFound(err) || (err == nil && n.DeletionTimestamp != nil) {
			return nil
		}
		return fmt.Errorf("namespace still there: %w", err)
	})
}

// Every team gets its own policies, not only the default team: two teams'
// "allow" policies admit only their own pods (and the ingress namespaces),
// never the other team's namespace.
func TestTeamNetworkPoliciesPerTeam(t *testing.T) {
	ctx := context.Background()
	a, b := seedTeam(t, "net-a", nil), seedTeam(t, "net-b", nil)
	for _, team := range []db.Team{a, b} {
		eventually(t, "policies of "+team.Slug, func() error {
			var np networkingv1.NetworkPolicy
			if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: team.Namespace, Name: workload.PolicyAllow}, &np); err != nil {
				return err
			}
			if np.Labels[v1alpha1.LabelTeam] != team.ID {
				return fmt.Errorf("labels %v", np.Labels)
			}
			for _, rule := range np.Spec.Ingress {
				for _, peer := range rule.From {
					if peer.NamespaceSelector != nil {
						name := peer.NamespaceSelector.MatchLabels[corev1.LabelMetadataName]
						if strings.HasPrefix(name, "ployd-t-") || name == "" {
							return fmt.Errorf("ingress from namespace %q", name)
						}
					} else if peer.PodSelector == nil {
						return fmt.Errorf("ingress from anywhere: %+v", peer)
					}
				}
			}
			var deny networkingv1.NetworkPolicy
			return k8sClient.Get(ctx, types.NamespacedName{Namespace: team.Namespace, Name: workload.PolicyDefaultDeny}, &deny)
		})
	}
}

// A team created before the outbox kind existed (no "team" row) still gets
// its namespace, quota and policies on the full resync.
func TestResyncCreatesEveryTeamNamespace(t *testing.T) {
	ctx := context.Background()
	team, err := store.Teams.Create(ctx, db.Team{Slug: "resync-a", Name: "resync-a"})
	if err != nil {
		t.Fatal(err)
	}
	o := &operator.Outbox{Store: &operator.Store{DB: store}, Projector: &operator.Projector{Client: k8sClient,
		Store:   &operator.Store{DB: store},
		Network: &workload.NetworkRules{IngressNamespaces: []string{"envoy-gateway-system", systemNS}}}}
	o.ResyncAll(ctx)
	eventually(t, "the resynced namespace", func() error {
		if _, err := getQuota(team.Namespace); err != nil {
			return err
		}
		var np networkingv1.NetworkPolicy
		return k8sClient.Get(ctx, types.NamespacedName{Namespace: team.Namespace, Name: workload.PolicyAllow}, &np)
	})
}

func setInstallQuota(t *testing.T, q *v1alpha1.TeamQuotaSpec) {
	t.Helper()
	ctx := context.Background()
	set := func(q *v1alpha1.TeamQuotaSpec) error {
		var pc v1alpha1.PloydConfig
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "ployd"}, &pc); err != nil {
			return err
		}
		pc.Spec.TeamQuota = q
		return k8sClient.Update(ctx, &pc)
	}
	if err := set(q); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = set(nil) })
}

// admitted checks the team namespace's admission (PodSecurity "restricted",
// LimitRange, ResourceQuota) takes a pod with spec, the pod template of
// something the operator rendered, then removes the pod.
func admitted(t *testing.T, ns, what string, spec corev1.PodSpec) {
	t.Helper()
	quotaReady(t, ns)
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, GenerateName: "admission-"}, Spec: *spec.DeepCopy()}
	if err := k8sClient.Create(context.Background(), p); err != nil {
		t.Fatalf("%s is not admitted in a restricted team namespace: %v", what, err)
	}
	_ = k8sClient.Delete(context.Background(), p)
}
