// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package main

import (
	"context"
	"log/slog"

	"github.com/thebluefowl/ployd/internal/apiserver"
	"github.com/thebluefowl/ployd/internal/db"
)

// streamDeps is what the WP-03 c/d packages (internal/apiserver/sse and
// internal/edgeserver) are built from.
type streamDeps struct {
	Store      *db.Store
	Install    apiserver.InstallConfig // MainDomain for hostnames
	Logger     *slog.Logger
	GRPCAddr   string // where the edge control server listens (:9090)
	EdgeToken  string // bearer token edges present (PLOYD_EDGE_TOKEN)
	BuilderURL string // ployd-build's log endpoint base
	S3         s3Config
}

// newStreams builds the SSE handlers (build logs, events). Until
// internal/apiserver/sse is wired here, the stream operations answer 501.
var newStreams = func(streamDeps) apiserver.Streams { return nil }

// startEdge runs the edge control server until ctx ends. Until
// internal/edgeserver is wired here, nothing listens on GRPCAddr.
var startEdge = func(ctx context.Context, _ streamDeps) error {
	<-ctx.Done()
	return nil
}
