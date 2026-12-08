// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package contracts embeds Ployd's shared contracts so Go code (the
// ployd.toml parser, the API's event writer, tests) validates against the
// exact files reviewed here. See README.md.
package contracts

import "embed"

// FS holds the contract files: openapi.yaml, edge.proto, permissions.yaml
// and the JSON schemas.
//
//go:embed openapi.yaml edge.proto permissions.yaml *.schema.json
var FS embed.FS

// Schema file names in FS.
const (
	ManifestSchema = "manifest.schema.json"
	RoutesSchema   = "routes.schema.json"
	EventsSchema   = "events.schema.json"
	PloydSchema    = "ployd.schema.json"
	OpenAPI        = "openapi.yaml"
	// Permissions is the RBAC permission list and default role templates,
	// validated by PermissionsSchema; internal/authz loads it.
	Permissions       = "permissions.yaml"
	PermissionsSchema = "permissions.schema.json"
)
