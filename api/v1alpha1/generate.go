// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package v1alpha1

// Deep-copy functions, and the CRD manifests into the chart's crds/
// directory so `helm install` installs them before any template.
//go:generate go tool -modfile=../../tools/go.mod controller-gen object crd paths=./... output:crd:artifacts:config=../../charts/ployd/crds
