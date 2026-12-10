// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build envtest

package operator_test

import (
	"context"
	"fmt"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/operator"
)

// TestHTTPJobIsProjectedAsJobCR: a job row (outbox kind "job") becomes a
// Job CR of type http owned by nothing in the cluster but its Project; a
// change and the deletion follow (WP-19a).
func TestHTTPJobIsProjectedAsJobCR(t *testing.T) {
	ctx := context.Background()
	s := seedProject(t, "crons")
	sched, path := "*/5 * * * *", "/api/cron/notes-poll"
	var job db.Job
	enqueue := func(fn func(r *db.Repos) error) {
		t.Helper()
		if err := store.WithTx(ctx, func(r *db.Repos) error {
			if err := fn(r); err != nil {
				return err
			}
			_, err := r.Outbox.Enqueue(ctx, "job", job.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	enqueue(func(r *db.Repos) (err error) {
		job, err = r.Jobs.Create(ctx, db.Job{ProjectID: s.prj.ID, Name: "notes-poll", Type: "http", Schedule: &sched,
			Path: &path, TimeoutSeconds: 60, Retries: 1, Enabled: true, DefinedInRepo: true})
		return err
	})
	key := types.NamespacedName{Namespace: s.ns(), Name: operator.CRName(job.ID)}
	eventually(t, "job CR", func() error {
		var cr v1alpha1.Job
		if err := k8sClient.Get(ctx, key, &cr); err != nil {
			return err
		}
		sp := cr.Spec
		if sp.Type != v1alpha1.JobHTTP || sp.HTTP == nil || sp.HTTP.Path != path || sp.HTTP.Method != "GET" ||
			sp.Schedule != sched || sp.ID != job.ID || sp.Suspend || sp.ProjectRef.Name != "crons" ||
			cr.Labels[operator.LabelJob] != job.ID || len(cr.OwnerReferences) != 1 || cr.OwnerReferences[0].Kind != "Project" {
			return fmt.Errorf("job CR = %+v %+v", cr.ObjectMeta, sp)
		}
		return nil
	})
	enqueue(func(r *db.Repos) error {
		job.Enabled = false
		_, err := r.Jobs.Update(ctx, job)
		return err
	})
	eventually(t, "suspended", func() error {
		var cr v1alpha1.Job
		if err := k8sClient.Get(ctx, key, &cr); err != nil {
			return err
		}
		if !cr.Spec.Suspend {
			return fmt.Errorf("not suspended")
		}
		return nil
	})
	enqueue(func(r *db.Repos) error { return r.Jobs.Delete(ctx, job.ID) })
	eventually(t, "job CR deleted", func() error {
		var cr v1alpha1.Job
		err := k8sClient.Get(ctx, key, &cr)
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("still there: %w", err)
	})
}
