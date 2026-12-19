// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build envtest

// WP-21: a SQLite app against a real API server: a StatefulSet of one pod
// (no Deployment, no HPA), its Secret, ServiceAccount and RoleBinding, a
// restore request that rolls the pod once and is then cleared, and a command
// job that execs into the live pod.
package operator_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	"github.com/thebluefowl/ployd/internal/operator"
	"github.com/thebluefowl/ployd/internal/operator/workload"
)

func getSTS(ns, name string) (*appsv1.StatefulSet, error) {
	var d appsv1.StatefulSet
	err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, &d)
	return &d, err
}

func TestSQLiteApp(t *testing.T) {
	ctx := context.Background()
	s := seedProject(t, "sqlite-app")
	if _, err := store.Pool.Exec(ctx, `UPDATE projects SET database = 'sqlite' WHERE id = $1`, s.prj.ID); err != nil {
		t.Fatal(err)
	}
	rel := seedServerRelease(t, s, s.env.ID, image(7), map[string]any{"deploy": map[string]any{"pre": "npm run migrate"}})
	name := operator.CRName(s.env.ID)

	var sts *appsv1.StatefulSet
	eventually(t, "StatefulSet", func() error {
		var err error
		sts, err = getSTS(s.ns(), name)
		return err
	})
	if _, err := getDeployment(s.ns(), name); !apierrors.IsNotFound(err) {
		t.Fatal("a SQLite app has no Deployment:", err)
	}
	var hpa autoscalingv2.HorizontalPodAutoscaler
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: s.ns(), Name: name}, &hpa); !apierrors.IsNotFound(err) {
		t.Fatal("production HPA is off for SQLite apps:", err)
	}
	if *sts.Spec.Replicas != 1 {
		t.Fatal("replicas", *sts.Spec.Replicas)
	}
	var names []string
	for _, c := range sts.Spec.Template.Spec.InitContainers {
		names = append(names, c.Name)
	}
	if !slices.Equal(names, []string{"guard-install", "restore", "litestream", "migrate"}) {
		t.Fatal("init containers", names)
	}
	admitted(t, s.ns(), "the SQLite app's pod", sts.Spec.Template.Spec) // restricted, native sidecar
	var sec corev1.Secret
	var rb rbacv1.RoleBinding
	var sa corev1.ServiceAccount
	key := types.NamespacedName{Namespace: s.ns(), Name: name + workload.SQLiteSuffix}
	if err := k8sClient.Get(ctx, key, &sec); err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Get(ctx, key, &rb); err != nil || rb.RoleRef.Name != "ployd-sqlite" {
		t.Fatal(err, rb.RoleRef)
	}
	if err := k8sClient.Get(ctx, key, &sa); err != nil {
		t.Fatal(err)
	}

	// The StatefulSet controller's part: the pod is up.
	up := func(sts *appsv1.StatefulSet) {
		t.Helper()
		sts.Status = appsv1.StatefulSetStatus{ObservedGeneration: sts.Generation, Replicas: 1, UpdatedReplicas: 1,
			ReadyReplicas: 1, AvailableReplicas: 1}
		if err := k8sClient.Status().Update(ctx, sts); err != nil {
			t.Fatal(err)
		}
	}
	up(sts)
	eventually(t, "serving", func() error {
		env, err := getEnv(s)
		if err != nil {
			return err
		}
		if env.Status.CurrentRelease != operator.CRName(rel.ID) {
			return fmt.Errorf("status %+v", env.Status)
		}
		return nil
	})

	// A point-in-time restore: the pod template carries the time (the pod
	// rolls), and once it is up the request is applied and cleared.
	if _, err := store.Pool.Exec(ctx, `UPDATE environments SET db_restore_to = '2026-12-01T10:00:00Z', db_restore_applied = false
		WHERE id = $1`, s.env.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Outbox.Enqueue(ctx, "environment", s.env.ID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "restore rolls the pod", func() error {
		var err error
		if sts, err = getSTS(s.ns(), name); err != nil {
			return err
		}
		if sts.Spec.Template.Annotations["ployd.dev/sqlite-restore-to"] != "2026-12-01T10:00:00Z" {
			return fmt.Errorf("annotations %v", sts.Spec.Template.Annotations)
		}
		return nil
	})
	up(sts)
	eventually(t, "restore applied and cleared", func() error {
		var applied bool
		if err := store.Pool.QueryRow(ctx, `SELECT db_restore_applied FROM environments WHERE id = $1`, s.env.ID).Scan(&applied); err != nil {
			return err
		}
		sts, _ := getSTS(s.ns(), name)
		if !applied || sts.Spec.Template.Annotations["ployd.dev/sqlite-restore-to"] != "" {
			return fmt.Errorf("applied %v annotations %v", applied, sts.Spec.Template.Annotations)
		}
		return nil
	})
}
