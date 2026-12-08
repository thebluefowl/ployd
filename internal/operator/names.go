// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"strings"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
)

// CRName is the Kubernetes name of the CR for a Postgres ID: the ID with
// "_" replaced by "-" (contracts/README.md). Project CRs use the slug.
func CRName(id string) string { return strings.ReplaceAll(id, "_", "-") }

// IDFromCRName reverses CRName for environment and release CRs
// ("env-01j..." -> "env_01j..."). The prefixes have no "-", so only the
// first one is replaced.
func IDFromCRName(name string) string { return strings.Replace(name, "-", "_", 1) }

// FieldOwner is the server-side apply field manager of everything the
// operator writes.
const FieldOwner = "ployd-operator"

// ployd labels for an object of a team, project, environment and release;
// empty values are left out.
func labels(teamID, projectID, envID, releaseID string) map[string]string {
	l := map[string]string{v1alpha1.LabelManagedBy: v1alpha1.ManagedByValue}
	for k, v := range map[string]string{
		v1alpha1.LabelTeam: teamID, v1alpha1.LabelProject: projectID,
		v1alpha1.LabelEnvironment: envID, v1alpha1.LabelRelease: releaseID,
	} {
		if v != "" {
			l[k] = v
		}
	}
	return l
}

// ManifestKey is where ployd-sync writes a release's SPA manifest.
func ManifestKey(releaseID string) string { return "manifests/" + releaseID + ".json" }

func paused(annotations map[string]string) bool {
	_, ok := annotations[v1alpha1.AnnotationPaused]
	return ok
}
