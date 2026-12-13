// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/thebluefowl/ployd/internal/apiserver"
	"github.com/thebluefowl/ployd/internal/apiserver/sse"
	"github.com/thebluefowl/ployd/internal/authz"
	"github.com/thebluefowl/ployd/internal/db"
	edgev1 "github.com/thebluefowl/ployd/internal/edge/v1"
	"github.com/thebluefowl/ployd/internal/edgeserver"
	"github.com/thebluefowl/ployd/internal/previews"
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
	// Previews (WP-12): where the edge sends visitors who must sign in,
	// the keys that verify their access tokens, and the cap settings.
	PublicURL       string
	AccessKeys      []*edgev1.AccessKey
	PreviewSettings func(context.Context) previews.Settings
}

// newStreams builds the SSE handlers (build logs, events).
func newStreams(d streamDeps) apiserver.Streams {
	return sse.New(sse.Config{Store: d.Store, Caller: sseCaller(d.Store), BuilderURL: d.BuilderURL, Logger: d.Logger})
}

// sseCaller turns the caller the API's guard put on the request into the
// SSE package's grants. A platform admin gets view on every team.
func sseCaller(store *db.Store) sse.CallerFunc {
	return func(r *http.Request) ([]sse.Grant, error) {
		c, ok := apiserver.CallerFrom(r.Context())
		if !ok {
			return nil, errors.New("not signed in")
		}
		var out []sse.Grant
		for id, m := range c.Memberships {
			out = append(out, sse.Grant{TeamID: id, Permissions: c.Permissions(id), ProjectIDs: m.ProjectIDs})
		}
		if !c.PlatformAdmin {
			return out, nil
		}
		p := db.Page{Limit: 500}
		for {
			teams, next, err := store.Teams.List(r.Context(), p)
			if err != nil {
				return nil, err
			}
			for _, t := range teams {
				out = append(out, sse.Grant{TeamID: t.ID, Permissions: []authz.Permission{authz.View}})
			}
			if next == "" {
				return out, nil
			}
			p.After = next
		}
	}
}

// startEdge starts the edge control server; it serves until ctx ends.
func startEdge(ctx context.Context, d streamDeps) error {
	deps := edgeserver.Deps{Store: d.Store, Addr: d.GRPCAddr, Token: d.EdgeToken, Logger: d.Logger,
		AccessKeys: d.AccessKeys, PreviewSettings: d.PreviewSettings,
		Settings: &edgev1.EdgeSettings{WakeTimeoutSeconds: 30, TrafficReportSeconds: 10}}
	if d.PublicURL != "" {
		deps.Settings.AuthUrl = strings.TrimRight(d.PublicURL, "/") + apiserver.EdgeAuthPath
	}
	if d.S3.Endpoint != "" {
		s3, err := edgeserver.NewS3(edgeserver.S3Config{Endpoint: d.S3.Endpoint, Bucket: d.S3.Bucket,
			Region: d.S3.Region, AccessKey: os.Getenv("AWS_ACCESS_KEY_ID"), SecretKey: os.Getenv("AWS_SECRET_ACCESS_KEY")})
		if err != nil {
			return err
		}
		deps.Objects = s3
	}
	if err := edgeserver.Start(ctx, deps); err != nil {
		return err
	}
	<-ctx.Done()
	return nil
}
