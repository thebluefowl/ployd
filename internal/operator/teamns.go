// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/operator/workload"
	"github.com/thebluefowl/ployd/internal/teamquota"
)

// Team namespaces (WP-18 d, main.md "Isolation per team namespace"): each
// team's workloads run in its own namespace (teams.namespace, which the API
// sets to ployd-t-<slug>), which the operator keeps as
//
//   - the Namespace, labelled with the team and with the PodSecurity
//     admission labels of the "restricted" profile (enforced, warned and
//     audited), so a pod that is not restricted is refused;
//   - a ResourceQuota and a LimitRange from the team's quota
//     (internal/teamquota: built-in, then PloydConfig spec.teamQuota, then
//     teams.quota);
//   - the WP-13 NetworkPolicies (default deny, then the Gateway,
//     ployd-system, DNS, the team's own pods and the internet), so one
//     team's pods cannot reach another team's.
//
// It is projected from the outbox kind "team" (written by ployd-api when a
// team is created, changed or deleted; its object_id is the team id) and,
// for every team in Postgres, at start and on every resync, and again
// whenever the PloydConfig's spec changes or one of these objects is edited
// or deleted by hand. A team whose row is gone has its namespace (and
// everything in it) deleted.

// Names of the per-team objects.
const (
	TeamQuotaName      = "ployd-team-quota"
	TeamLimitRangeName = "ployd-team-limits"
)

// PodSecurity admission labels of a team namespace: "restricted",
// enforced at the latest version.
var podSecurityLabels = map[string]string{
	"pod-security.kubernetes.io/enforce":         "restricted",
	"pod-security.kubernetes.io/enforce-version": "latest",
	"pod-security.kubernetes.io/warn":            "restricted",
	"pod-security.kubernetes.io/warn-version":    "latest",
	"pod-security.kubernetes.io/audit":           "restricted",
	"pod-security.kubernetes.io/audit-version":   "latest",
}

// TeamRow is a team as the operator projects it.
type TeamRow struct {
	ID        string         `db:"id"`
	Slug      string         `db:"slug"`
	Namespace string         `db:"namespace"`
	Quota     map[string]any `db:"quota"`
}

// Team returns the team with id.
func (s *Store) Team(ctx context.Context, id string) (TeamRow, error) {
	return get[TeamRow](ctx, s.DB.Pool, `SELECT id, slug, namespace, quota FROM teams WHERE id = $1`, id)
}

// TeamIDs lists every team, for a full resync.
func (s *Store) TeamIDs(ctx context.Context) ([]string, error) {
	return ids(ctx, s.DB.Pool, `SELECT id FROM teams ORDER BY id`)
}

// TeamObjects renders a team's namespace and what it holds: the Namespace,
// the ResourceQuota, the LimitRange and (when network is set) the
// NetworkPolicies. install is PloydConfig spec.teamQuota (nil: none).
func TeamObjects(team TeamRow, install *v1alpha1.TeamQuotaSpec, network *workload.NetworkRules) []client.Object {
	q := teamquota.Effective(install, teamquota.FromMap(team.Quota))
	nsLabels := labels(team.ID, "", "", "")
	nsLabels[v1alpha1.LabelHTTPRoutes] = "true"
	for k, v := range podSecurityLabels {
		nsLabels[k] = v
	}
	objs := []client.Object{
		&corev1.Namespace{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
			ObjectMeta: metav1.ObjectMeta{Name: team.Namespace, Labels: nsLabels}},
		&corev1.ResourceQuota{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ResourceQuota"},
			ObjectMeta: metav1.ObjectMeta{Namespace: team.Namespace, Name: TeamQuotaName, Labels: labels(team.ID, "", "", "")},
			Spec:       corev1.ResourceQuotaSpec{Hard: quotaHard(q)}},
		&corev1.LimitRange{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "LimitRange"},
			ObjectMeta: metav1.ObjectMeta{Namespace: team.Namespace, Name: TeamLimitRangeName, Labels: labels(team.ID, "", "", "")},
			Spec:       corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{limitItem(q)}}},
	}
	if network != nil {
		for _, np := range network.NetworkPolicies(team.Namespace, team.ID) {
			objs = append(objs, np)
		}
	}
	return objs
}

// quotaHard is the ResourceQuota of q. CPU is a request total only: a CPU
// limit would throttle apps for no isolation gain (memory is limited).
func quotaHard(q v1alpha1.TeamQuotaSpec) corev1.ResourceList {
	hard := corev1.ResourceList{}
	set := func(name corev1.ResourceName, v string) {
		if qty, err := resource.ParseQuantity(v); err == nil && v != "" {
			hard[name] = qty
		}
	}
	set(corev1.ResourceRequestsCPU, q.CPU)
	set(corev1.ResourceRequestsMemory, q.Memory)
	set(corev1.ResourceLimitsMemory, q.Memory)
	set(corev1.ResourceRequestsStorage, q.Storage)
	if q.Pods > 0 {
		hard[corev1.ResourcePods] = *resource.NewQuantity(int64(q.Pods), resource.DecimalSI)
	}
	return hard
}

// limitItem gives a container that names no requests or memory limit the
// team's defaults, so the quota (which needs them) admits it.
func limitItem(q v1alpha1.TeamQuotaSpec) corev1.LimitRangeItem {
	item := corev1.LimitRangeItem{Type: corev1.LimitTypeContainer,
		DefaultRequest: corev1.ResourceList{}, Default: corev1.ResourceList{}}
	if v, err := resource.ParseQuantity(q.DefaultCPURequest); err == nil && q.DefaultCPURequest != "" {
		item.DefaultRequest[corev1.ResourceCPU] = v
	}
	if v, err := resource.ParseQuantity(q.DefaultMemoryRequest); err == nil && q.DefaultMemoryRequest != "" {
		item.DefaultRequest[corev1.ResourceMemory] = v
	}
	if v, err := resource.ParseQuantity(q.DefaultMemoryLimit); err == nil && q.DefaultMemoryLimit != "" {
		item.Default[corev1.ResourceMemory] = v
	}
	return item
}

// teamMemo remembers what was last applied for each team, so the
// namespace check every project, environment and release projection makes
// costs one Postgres read when nothing changed.
type teamMemo struct {
	mu sync.Mutex
	m  map[string]string
}

func (t *teamMemo) same(id, fp string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.m[id] == fp
}

func (t *teamMemo) set(id, fp string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[string]string{}
	}
	if fp == "" {
		delete(t.m, id)
	} else {
		t.m[id] = fp
	}
}

// ApplyTeam projects a team's namespace and what it holds (outbox kind
// "team", the resync and the team-namespace controller), or deletes the
// namespace when the team is gone.
func (p *Projector) ApplyTeam(ctx context.Context, id string) error {
	return p.applyTeam(ctx, id, true)
}

// ensureTeam makes sure the team namespace exists before a project's CRs
// go into it; it reapplies only when what it would write changed.
func (p *Projector) ensureTeam(ctx context.Context, id string) error {
	return p.applyTeam(ctx, id, false)
}

func (p *Projector) applyTeam(ctx context.Context, id string, force bool) error {
	team, err := p.Store.Team(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return p.deleteTeam(ctx, id)
	}
	if err != nil {
		return err
	}
	install, err := p.installQuota(ctx)
	if err != nil {
		return err
	}
	objs := TeamObjects(team, install, p.Network)
	b, err := json.Marshal(objs)
	if err != nil {
		return err
	}
	fp := string(b)
	if !force && p.teams.same(id, fp) {
		return nil
	}
	for _, o := range objs {
		if err := p.apply(ctx, o, nil); err != nil {
			p.teams.set(id, "")
			return err
		}
	}
	p.teams.set(id, fp)
	return nil
}

// installQuota is PloydConfig spec.teamQuota (nil without one).
func (p *Projector) installQuota(ctx context.Context) (*v1alpha1.TeamQuotaSpec, error) {
	var cfg v1alpha1.PloydConfig
	if err := p.Client.Get(ctx, types.NamespacedName{Name: PloydConfigName}, &cfg); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, err
	}
	return cfg.Spec.TeamQuota, nil
}

// deleteTeam deletes the namespaces Ployd made for team id (found by label,
// so it works after the row is gone) and the ReferenceGrants that let the
// edge reach them.
func (p *Projector) deleteTeam(ctx context.Context, id string) error {
	p.teams.set(id, "")
	sel := client.MatchingLabels{v1alpha1.LabelTeam: id, v1alpha1.LabelManagedBy: v1alpha1.ManagedByValue}
	var nss corev1.NamespaceList
	if err := p.Client.List(ctx, &nss, sel); err != nil {
		return err
	}
	for i := range nss.Items {
		ns := &nss.Items[i]
		if paused(ns.Annotations) || ns.DeletionTimestamp != nil {
			continue
		}
		if err := p.Client.Delete(ctx, ns); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	grants := &unstructured.UnstructuredList{}
	grants.SetGroupVersionKind(ReferenceGrantGVK.GroupVersion().WithKind(ReferenceGrantGVK.Kind + "List"))
	if err := p.Client.List(ctx, grants, sel); err != nil {
		if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
			return nil // no Gateway API installed
		}
		return err
	}
	for i := range grants.Items {
		if err := p.Client.Delete(ctx, &grants.Items[i]); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

// resyncTeams projects every team; failures are counted and logged by the
// caller.
func (p *Projector) resyncTeams(ctx context.Context, failed func(id string, err error)) error {
	ids, err := p.Store.TeamIDs(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := p.ApplyTeam(ctx, id); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			failed(id, err)
		}
	}
	return nil
}

// TeamNamespaceReconciler puts a team's namespace objects back when they
// are edited or deleted by hand, and reapplies every team when the
// PloydConfig's spec (the install quota) changes. Its requests are named
// after the team id.
type TeamNamespaceReconciler struct {
	Store     *Store
	Projector *Projector
}

// Reconcile implements reconcile.Reconciler.
func (r *TeamNamespaceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	return ctrl.Result{}, r.Projector.ApplyTeam(ctx, req.Name)
}

func setupTeamNamespaces(mgr ctrl.Manager, store *Store, p *Projector) error {
	byTeam := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
		id := o.GetLabels()[v1alpha1.LabelTeam]
		if id == "" || o.GetLabels()[v1alpha1.LabelManagedBy] != v1alpha1.ManagedByValue {
			return nil
		}
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: id}}}
	})
	allTeams := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request {
		ids, err := store.TeamIDs(ctx)
		if err != nil {
			mgr.GetLogger().Error(err, "team namespaces: list teams")
			return nil
		}
		out := make([]reconcile.Request, len(ids))
		for i, id := range ids {
			out[i] = reconcile.Request{NamespacedName: types.NamespacedName{Name: id}}
		}
		return out
	})
	managed := builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
		return o.GetLabels()[v1alpha1.LabelManagedBy] == v1alpha1.ManagedByValue && o.GetLabels()[v1alpha1.LabelTeam] != ""
	}))
	return ctrl.NewControllerManagedBy(mgr).Named("teamnamespace").
		Watches(&corev1.Namespace{}, byTeam, managed).
		Watches(&corev1.ResourceQuota{}, byTeam, managed).
		Watches(&corev1.LimitRange{}, byTeam, managed).
		Watches(&v1alpha1.PloydConfig{}, allTeams, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(&TeamNamespaceReconciler{Store: store, Projector: p})
}
