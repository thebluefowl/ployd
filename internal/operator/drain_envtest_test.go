// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build envtest

package operator_test

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/operator"
)

// pendingProbe stands in for workload.InflightProbe (envtest runs no pods):
// every environment reports n pending tasks.
type pendingProbe struct{ n atomic.Int32 }

func (p *pendingProbe) Pending(context.Context, []client.Object) (int, error) {
	return int(p.n.Load()), nil
}

var fakeInflight pendingProbe

// WP-16: a preview only goes to sleep once its pods report no pending
// waitUntil work; until then it keeps its pods and says why.
func TestPreviewSleepWaitsForPendingWork(t *testing.T) {
	ctx := context.Background()
	fakeInflight.n.Store(2)
	t.Cleanup(func() { fakeInflight.n.Store(0) })
	s := seedProject(t, "srv-drain")
	branch := "feat"
	prev, err := store.Environments.Create(ctx, db.Environment{ProjectID: s.prj.ID, Kind: "preview", RefBranch: &branch,
		Hostname: "srv-drain-feat." + mainDomain})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Pool.Exec(ctx, `UPDATE environments SET asleep = true WHERE id = $1`, prev.ID); err != nil {
		t.Fatal(err)
	}
	seedServerRelease(t, s, prev.ID, image(7), nil)
	ps := s
	ps.env = prev
	name := operator.CRName(prev.ID)
	eventually(t, "waiting to sleep", func() error {
		env, err := getEnv(ps)
		if err != nil {
			return err
		}
		c := meta.FindStatusCondition(env.Status.Conditions, "Ready")
		if c == nil || c.Reason != "WaitingToSleep" || !strings.Contains(c.Message, "2 pending") {
			return fmt.Errorf("conditions %+v", env.Status.Conditions)
		}
		if env.Status.Phase == v1alpha1.PhaseSleeping {
			return fmt.Errorf("asleep with pending work")
		}
		return nil
	})
	if d, err := getDeployment(s.ns(), name); err == nil && d.Spec.Replicas != nil && *d.Spec.Replicas == 0 {
		t.Fatal("scaled to zero with pending work")
	} else if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}

	fakeInflight.n.Store(0)
	eventually(t, "asleep once the work is done", func() error {
		d, err := getDeployment(s.ns(), name)
		if err != nil {
			return err
		}
		if d.Spec.Replicas == nil || *d.Spec.Replicas != 0 {
			return fmt.Errorf("replicas %v", d.Spec.Replicas)
		}
		if d.Status.ObservedGeneration != d.Generation {
			d.Status.ObservedGeneration = d.Generation
			if err := k8sClient.Status().Update(ctx, d); err != nil {
				return err
			}
		}
		env, err := getEnv(ps)
		if err != nil {
			return err
		}
		if env.Status.Phase != v1alpha1.PhaseSleeping {
			return fmt.Errorf("phase %s", env.Status.Phase)
		}
		return nil
	})
}
