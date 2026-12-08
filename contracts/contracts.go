// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package contracts embeds Ployd's shared contracts so Go code (the
// ployd.toml parser, the API's event writer, tests) validates against the
// exact files reviewed here. See README.md.
package contracts

import "embed"

// FS holds the contract files: openapi.yaml, edge.proto and the JSON
// schemas.
//
//go:embed openapi.yaml edge.proto *.schema.json
var FS embed.FS

// Schema file names in FS.
const (
	ManifestSchema = "manifest.schema.json"
	RoutesSchema   = "routes.schema.json"
	EventsSchema   = "events.schema.json"
	PloydSchema    = "ployd.schema.json"
	OpenAPI        = "openapi.yaml"
)
