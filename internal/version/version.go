// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package version holds build information set at link time:
//
//	go build -ldflags "-X github.com/thebluefowl/ployd/internal/version.Version=v0.1.0 \
//	  -X github.com/thebluefowl/ployd/internal/version.Commit=$(git rev-parse HEAD)"
package version

// Version is the release version, "dev" for local builds.
var Version = "dev"

// Commit is the git commit the binary was built from.
var Commit = "unknown"

// String is "<version> (<commit>)".
func String() string { return Version + " (" + Commit + ")" }
