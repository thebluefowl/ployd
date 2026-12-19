// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package ploydchart embeds the chart's CRDs so ployd-operator can apply
// them itself (WP-33); Helm never updates files in crds/ after install.
package ploydchart

import "embed"

// CRDs holds crds/*.yaml.
//
//go:embed crds/*.yaml
var CRDs embed.FS
