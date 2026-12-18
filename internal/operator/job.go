// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"context"
	"errors"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
)

// LabelJob carries a Job CR's Postgres job ID, so the CR can be found
// (and deleted) once the row is gone.
const LabelJob = "ployd.dev/job"

// JobRow is a job with its project's slug and namespace.
type JobRow struct {
	ID             string  `db:"id"`
	ProjectID      string  `db:"project_id"`
	Name           string  `db:"name"`
	Type           string  `db:"type"`
	Schedule       *string `db:"schedule"`
	TimeZone       string  `db:"time_zone"`
	Path           *string `db:"path"`
	Method         string  `db:"method"`
	Command        *string `db:"command"`
	TimeoutSeconds int32   `db:"timeout_seconds"`
	Retries        int32   `db:"retries"`
	Enabled        bool    `db:"enabled"`
}

// Job returns the job with id.
func (s *Store) Job(ctx context.Context, id string) (JobRow, error) {
	return get[JobRow](ctx, s.DB.Pool, `SELECT id, project_id, name, type, schedule, time_zone, path, method, command,
		timeout_seconds, retries, enabled FROM jobs WHERE id = $1`, id)
}

// JobIDs lists every job, for a full resync.
func (s *Store) JobIDs(ctx context.Context) ([]string, error) {
	return ids(ctx, s.DB.Pool, `SELECT id FROM jobs ORDER BY id`)
}

// ApplyJob projects a job (WP-19a) into a Job CR owned by its Project.
// HTTP jobs own nothing in the cluster: ployd-api's scheduler runs them,
// and the CR only reflects them. Command jobs (WP-19b) are projected the
// same way and run from their CR (commandjob.go).
func (p *Projector) ApplyJob(ctx context.Context, id string) error {
	row, err := p.Store.Job(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return p.deleteAll(ctx, &v1alpha1.JobList{}, LabelJob, id)
	}
	if err != nil {
		return err
	}
	prj, err := p.Store.Project(ctx, row.ProjectID)
	if err != nil {
		return err
	}
	owner, err := p.applyProject(ctx, prj)
	if err != nil {
		return err
	}
	return p.apply(ctx, jobCR(prj, row), owner)
}

func jobCR(prj ProjectRow, row JobRow) *v1alpha1.Job {
	l := labels(prj.TeamID, prj.ID, "", "")
	l[LabelJob] = row.ID
	spec := v1alpha1.JobSpec{ID: row.ID, ProjectRef: v1alpha1.ObjectRef{Name: prj.Slug}, Type: v1alpha1.JobType(row.Type),
		Schedule: deref(row.Schedule), TimeZone: row.TimeZone, TimeoutSeconds: row.TimeoutSeconds, Retries: row.Retries,
		Suspend: !row.Enabled}
	switch row.Type {
	case string(v1alpha1.JobHTTP):
		spec.HTTP = &v1alpha1.HTTPJob{Path: deref(row.Path), Method: row.Method}
	case string(v1alpha1.JobCommand):
		spec.Command = &v1alpha1.CommandJob{Command: []string{"sh", "-c", deref(row.Command)}}
	}
	return &v1alpha1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: prj.Namespace, Name: CRName(row.ID), Labels: l},
		Spec:       spec,
	}
}
