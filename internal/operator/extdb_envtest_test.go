// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build envtest

package operator_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/operator"
)

// dbCheckImage is the test image the suite's operator renders.
const dbCheckImage = "registry.test/ployd-operator:envtest"

// WP-23: saving a connection starts a reachability test as a Job in the
// team namespace, whose pod the restricted PodSecurity admits.
func TestDBCheckJobRunsInTheTeamNamespace(t *testing.T) {
	ctx := context.Background()
	s := seedProject(t, "dbc-check")
	conn, err := store.DBConnections.Create(ctx, db.DBConnection{TeamID: s.team.ID, Name: "main", Engine: "postgres",
		URL: "postgres://app:hunter2-secret@db.example.com/app"}, true)
	if err != nil {
		t.Fatal(err)
	}
	var job batchv1.Job
	eventually(t, "the test Job", func() error {
		var jobs batchv1.JobList
		if err := k8sClient.List(ctx, &jobs, client.InNamespace(s.ns()),
			client.MatchingLabels{operator.LabelDBConnection: conn.ID}); err != nil {
			return err
		}
		if len(jobs.Items) != 1 {
			return fmt.Errorf("%d jobs", len(jobs.Items))
		}
		job = jobs.Items[0]
		return nil
	})
	if job.Spec.Template.Spec.Containers[0].Image != dbCheckImage || job.Labels[v1alpha1.LabelTeam] != s.team.ID {
		t.Fatalf("job %+v", job)
	}
	if strings.Contains(fmt.Sprint(job.Spec.Template.Spec.Containers[0].Env), "hunter2") {
		t.Fatal("credentials in the test pod")
	}
	admitted(t, s.ns(), "the db check pod", job.Spec.Template.Spec) // restricted
}

// WP-23 acceptance: a linked connection appears as an env var in the next
// deploy: the environment's runtime Secret carries it.
func TestLinkedDatabaseReachesTheNextDeploy(t *testing.T) {
	ctx := context.Background()
	s := seedProject(t, "dbc-link")
	conn, err := store.DBConnections.Create(ctx, db.DBConnection{TeamID: s.team.ID, Name: "main", Engine: "postgres",
		URL: "postgres://app:pw@db.example.com/app"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.DBConnections.CreateLink(ctx, db.ProjectDBLink{ProjectID: s.prj.ID, DBConnectionID: conn.ID,
		EnvVarName: "DATABASE_URL", Scope: "production"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DBConnections.CreateLink(ctx, db.ProjectDBLink{ProjectID: s.prj.ID, DBConnectionID: conn.ID,
		EnvVarName: "PREVIEW_ONLY_URL", Scope: "preview"}); err != nil {
		t.Fatal(err)
	}
	seedServerRelease(t, s, s.env.ID, image(31), nil)
	name := operator.CRName(s.env.ID)
	eventually(t, "the runtime Secret", func() error {
		var sec corev1.Secret
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: s.ns(), Name: name + operator.EnvSecretSuffix}, &sec); err != nil {
			return err
		}
		if got := string(sec.Data["DATABASE_URL"]); got != "postgres://app:pw@db.example.com/app?sslmode=require" {
			return fmt.Errorf("DATABASE_URL %q", got)
		}
		if _, ok := sec.Data["PREVIEW_ONLY_URL"]; ok {
			return errors.New("a preview link reached production")
		}
		var dep appsv1.Deployment
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: s.ns(), Name: name}, &dep); err != nil {
			return err
		}
		if len(dep.Spec.Template.Spec.Containers) == 0 || len(dep.Spec.Template.Spec.Containers[0].EnvFrom) != 1 {
			return errors.New("the pods do not read the Secret")
		}
		return nil
	})
}
