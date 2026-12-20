// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package helm is the helm workload driver (WP-29). The chart was rendered
// at build time (internal/build/render) into the same bundle a manifests
// release has, so it is applied, pruned, rolled back and judged ready the
// same way: this is workload/manifests under the helm type.
package helm

import (
	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/operator/workload/manifests"
)

// Driver is the helm driver.
type Driver struct{ manifests.Driver }

// New returns the helm driver; crashLoopRestarts as for manifests.
func New(crashLoopRestarts int32) Driver {
	return Driver{manifests.Driver{Workload: v1alpha1.WorkloadHelm, CrashLoopRestarts: crashLoopRestarts}}
}
