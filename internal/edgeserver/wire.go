// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/keepalive"

	"github.com/thebluefowl/ployd/internal/db"
	edgev1 "github.com/thebluefowl/ployd/internal/edge/v1"
	"github.com/thebluefowl/ployd/internal/previews"
)

// DefaultAddr is the edge control gRPC port.
const DefaultAddr = ":9090"

// Deps is what cmd/ployd-api hands Start. Empty fields are read from the
// environment: Token from PLOYD_EDGE_TOKEN, Objects from PLOYD_S3_* /
// AWS_* (S3ConfigFromEnv; no endpoint means routes/current.json is not
// written, with a warning).
type Deps struct {
	Store   *db.Store // required
	Addr    string    // default ":9090"
	Token   string
	Objects ObjectStore
	Logger  *slog.Logger
	// Settings, AccessKeys and PreviewSettings go to Config (WP-12).
	Settings        *edgev1.EdgeSettings
	AccessKeys      []*edgev1.AccessKey
	PreviewSettings func(context.Context) previews.Settings
}

// Start listens on Deps.Addr and serves the edge control stream until ctx
// ends. It returns at once: an error only when the server cannot start
// (no store, no token, bad S3 config, port taken). The route map loads in
// the background; a replica that connects before it has loaded gets
// Unavailable and retries.
func Start(ctx context.Context, d Deps) error {
	if d.Store == nil {
		return errors.New("edgeserver: no store")
	}
	log := d.Logger
	if log == nil {
		log = slog.Default()
	}
	if d.Token == "" {
		d.Token = os.Getenv("PLOYD_EDGE_TOKEN")
	}
	if d.Token == "" {
		return errors.New("edgeserver: PLOYD_EDGE_TOKEN is not set")
	}
	if d.Objects == nil {
		if cfg, ok := S3ConfigFromEnv(); ok {
			s3, err := NewS3(cfg)
			if err != nil {
				return err
			}
			d.Objects = s3
		} else {
			log.Warn("PLOYD_S3_ENDPOINT is not set: routes/current.json will not be written")
		}
	}
	if d.Addr == "" {
		d.Addr = DefaultAddr
	}
	lis, err := (&net.ListenConfig{}).Listen(ctx, "tcp", d.Addr)
	if err != nil {
		return fmt.Errorf("edgeserver: listen %s: %w", d.Addr, err)
	}
	srv := New(Config{Store: d.Store, Token: d.Token, Objects: d.Objects, Logger: log, Settings: d.Settings,
		AccessKeys: d.AccessKeys, PreviewSettings: d.PreviewSettings})
	g := NewGRPCServer()
	srv.Register(g)
	go func() {
		for {
			err := srv.Run(ctx)
			if ctx.Err() != nil {
				return
			}
			log.Error("edge route map failed to load; retrying", "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
		}
	}()
	go func() {
		<-ctx.Done()
		g.Stop() // streams never end on their own, so no graceful wait
	}()
	go func() {
		log.Info("edge control server listening", "addr", d.Addr)
		if err := g.Serve(lis); err != nil {
			log.Error("edge control server stopped", "err", err)
		}
	}()
	return nil
}

// NewGRPCServer returns a gRPC server with keepalives suited to long-lived
// edge streams.
func NewGRPCServer(opts ...grpc.ServerOption) *grpc.Server {
	base := []grpc.ServerOption{
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: 30 * time.Second, Timeout: 10 * time.Second}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 10 * time.Second, PermitWithoutStream: true}),
	}
	return grpc.NewServer(append(base, opts...)...)
}
