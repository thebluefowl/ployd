// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Command ployd-operator projects Postgres into Ployd's CRs and reconciles
// them (internal/operator). It runs with leader election, so two replicas
// are safe, serves Prometheus metrics and /healthz, /readyz.
//
// Postgres: PLOYD_DATABASE_URL. Only ployd-api migrates; the operator waits
// until the schema it needs is there.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/go-logr/logr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/operator"
	"github.com/thebluefowl/ployd/internal/version"
)

func main() {
	var (
		metricsAddr = flag.String("metrics-addr", ":8080", "Prometheus metrics address")
		probeAddr   = flag.String("health-addr", ":8081", "/healthz and /readyz address")
		leaderElect = flag.Bool("leader-elect", true, "use leader election (needed with more than one replica)")
		namespace   = flag.String("namespace", envOr("POD_NAMESPACE", "ployd-system"), "the control-plane namespace (ployd-system)")
		gw          = operator.GatewayConfig{}
		keep        = flag.Int("keep-releases", operator.KeepReleases, "releases kept per environment besides pinned ones")
		showVersion = flag.Bool("version", false, "print the version and exit")
	)
	flag.BoolVar(&gw.Enabled, "gateway", false, "own the shared Gateway, the wildcard Certificate and the SPA HTTPRoutes")
	flag.StringVar(&gw.ClassName, "gateway-class", "ployd", "GatewayClass of the shared Gateway")
	flag.StringVar(&gw.Issuer, "issuer", "ployd-dev-ca", "cert-manager issuer of the wildcard certificate")
	flag.StringVar(&gw.IssuerKind, "issuer-kind", "ClusterIssuer", "kind of that issuer (ClusterIssuer or Issuer)")
	flag.StringVar(&gw.EdgeService, "edge-service", "ployd-edge", "ployd-edge Service in the control-plane namespace")
	flag.Int64Var(&gw.EdgePort, "edge-port", 80, "port of the ployd-edge Service")
	flag.Parse()
	if *showVersion {
		fmt.Println(version.String())
		return
	}
	gw.Namespace = *namespace
	logger := logr.FromSlogHandler(slog.NewJSONHandler(os.Stderr, nil))
	ctrl.SetLogger(logger)
	if err := run(logger, *metricsAddr, *probeAddr, *leaderElect, operator.Config{Gateway: gw, KeepReleases: *keep}); err != nil {
		logger.Error(err, "ployd-operator stopped")
		os.Exit(1)
	}
}

func run(logger logr.Logger, metricsAddr, probeAddr string, leaderElect bool, cfg operator.Config) error {
	ctx := ctrl.SetupSignalHandler()
	url := os.Getenv("PLOYD_DATABASE_URL")
	if url == "" {
		return errors.New("PLOYD_DATABASE_URL is not set")
	}
	store, err := waitForSchema(ctx, logger, url)
	if err != nil {
		return err
	}
	defer store.DB.Close()

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                        operator.Scheme(),
		Metrics:                       metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress:        probeAddr,
		LeaderElection:                leaderElect,
		LeaderElectionID:              "ployd-operator.ployd.dev",
		LeaderElectionNamespace:       cfg.Gateway.Namespace,
		LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		return err
	}
	if err := operator.Setup(mgr, store, cfg); err != nil {
		return err
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("readyz", func(r *http.Request) error { return store.DB.Pool.Ping(r.Context()) }); err != nil {
		return err
	}
	logger.Info("ployd-operator starting", "version", version.String(), "gateway", cfg.Gateway.Enabled)
	return mgr.Start(ctx)
}

// waitForSchema connects to Postgres and waits until ployd-api has run the
// migrations the operator needs.
func waitForSchema(ctx context.Context, logger logr.Logger, url string) (*operator.Store, error) {
	for {
		s, err := db.Open(ctx, url, nil)
		if err == nil {
			store := &operator.Store{DB: s}
			var ok bool
			ok, err = store.SchemaReady(ctx)
			if err == nil && ok {
				return store, nil
			}
			s.Close()
			if err == nil {
				err = errors.New("schema not migrated yet")
			}
		}
		logger.Info("waiting for Postgres", "err", err.Error())
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
