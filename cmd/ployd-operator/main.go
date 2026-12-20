// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Command ployd-operator projects Postgres into Ployd's CRs and reconciles
// them (internal/operator). It runs with leader election, so two replicas
// are safe, serves Prometheus metrics and /healthz, /readyz.
//
// Postgres: PLOYD_DATABASE_URL. Only ployd-api migrates; the operator waits
// until the schema it needs is there. At start it applies the chart's CRDs
// (server-side, forward only; --apply-crds, WP-33).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/go-logr/logr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	ploydchart "github.com/thebluefowl/ployd/charts/ployd"
	"github.com/thebluefowl/ployd/internal/build/objstore"
	"github.com/thebluefowl/ployd/internal/crypto/envelope"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/extdb"
	"github.com/thebluefowl/ployd/internal/operator"
	"github.com/thebluefowl/ployd/internal/operator/crds"
	"github.com/thebluefowl/ployd/internal/operator/workload"
	"github.com/thebluefowl/ployd/internal/sqliteguard"
	"github.com/thebluefowl/ployd/internal/version"
)

func main() {
	// The external database reachability test runs this image in a team
	// namespace as `ployd-operator dbcheck` (WP-23).
	if len(os.Args) > 1 && os.Args[1] == "dbcheck" {
		os.Exit(extdb.Main())
	}
	// A SQLite app's pods run this binary as the guard, and its command jobs
	// as the exec client (WP-21).
	if len(os.Args) > 2 && os.Args[1] == "sqlite-guard" {
		os.Exit(sqliteguard.Main(os.Args[2:]))
	}
	var (
		metricsAddr = flag.String("metrics-addr", ":8080", "Prometheus metrics address")
		probeAddr   = flag.String("health-addr", ":8081", "/healthz and /readyz address")
		leaderElect = flag.Bool("leader-elect", true, "use leader election (needed with more than one replica)")
		namespace   = flag.String("namespace", envOr("POD_NAMESPACE", "ployd-system"), "the control-plane namespace (ployd-system)")
		gw          = operator.GatewayConfig{}
		keep        = flag.Int("keep-releases", operator.KeepReleases, "releases kept per environment besides pinned ones")
		applyCRDs   = flag.Bool("apply-crds", true, "apply the CRDs embedded in this release at start (forward only)")
		showVersion = flag.Bool("version", false, "print the version and exit")
		wl          = operator.WorkloadConfig{}
		minRep      = flag.Int("min-replicas", 1, "pods of a production server app at least (2 in the standard profile, 1 in small)")
		maxRep      = flag.Int("max-replicas", 4, "pod ceiling of one environment when the team's settings name none")
		netpol      = flag.Bool("network-policies", true, "default-deny NetworkPolicies in team namespaces")
		ingressNS   = flag.String("ingress-namespaces", "envoy-gateway-system", "comma-separated namespaces that may connect to app pods")
		blocked     = flag.String("blocked-cidrs", "", "comma-separated ranges app pods never reach (default: private, link-local and loopback ranges)")
		dbImage     = flag.String("dbcheck-image", os.Getenv("PLOYD_DBCHECK_IMAGE"), "image of the external database reachability test (ployd-operator's own)")
		keyDir      = flag.String("install-key-dir", envOr("PLOYD_INSTALL_KEY_DIR", "/var/run/ployd/install-key"), "install key directory (decrypts runtime env)")
	)
	var alerts operator.AlertRulesConfig
	flag.StringVar(&alerts.Namespace, "alert-rules-namespace", "", "namespace of the ConfigMap ployd-alert-rules (the Prometheus rule file); empty: alert rules are not projected")
	flag.StringVar(&alerts.PrometheusURL, "prometheus-url", "", "Prometheus to reload after the rule file changes (bundled one only)")
	flag.StringVar(&wl.NodeServer.SQLite.LitestreamImage, "litestream-image", os.Getenv("PLOYD_LITESTREAM_IMAGE"),
		"Litestream image of SQLite apps (pinned by version); empty: SQLite apps are refused")
	flag.StringVar(&wl.NodeServer.SQLite.GuardImage, "sqlite-guard-image", os.Getenv("PLOYD_DBCHECK_IMAGE"),
		"image of the SQLite guard and exec client (ployd-operator's own)")
	flag.StringVar(&wl.NodeServer.SQLite.ClusterRole, "sqlite-cluster-role", "ployd-sqlite",
		"ClusterRole bound to a SQLite app's ServiceAccount (Leases, pods/exec)")
	sqliteEgress := flag.String("sqlite-egress-cidrs", "", "comma-separated ranges a SQLite app's pod may reach besides the internet (the object store, the API server)")
	flag.DurationVar(&wl.RolloutTimeout, "rollout-timeout", 5*time.Minute, "how long new pods may take to become ready before the deploy fails")
	pre := operator.PreDeployConfig{}
	flag.DurationVar(&pre.DefaultTimeout, "pre-deploy-timeout", operator.DefaultPreDeployTimeout,
		"how long a pre-deploy command ([deploy] pre) may run when ployd.toml sets no deploy.pre_timeout")
	flag.BoolVar(&gw.Enabled, "gateway", false, "own the shared Gateway, the wildcard Certificate and the SPA HTTPRoutes")
	flag.StringVar(&gw.ClassName, "gateway-class", "ployd", "GatewayClass of the shared Gateway")
	flag.StringVar(&gw.Issuer, "issuer", "ployd-dev-ca", "cert-manager issuer of the wildcard certificate")
	flag.StringVar(&gw.IssuerKind, "issuer-kind", "ClusterIssuer", "kind of that issuer (ClusterIssuer or Issuer)")
	flag.StringVar(&gw.EdgeService, "edge-service", "ployd-edge", "ployd-edge Service in the control-plane namespace")
	flag.Int64Var(&gw.EdgePort, "edge-port", 80, "port of the ployd-edge Service")
	flag.StringVar(&gw.DomainIssuer, "domain-issuer", "", "cert-manager issuer of custom-domain certificates (HTTP-01); empty: --issuer")
	flag.StringVar(&gw.DomainIssuerKind, "domain-issuer-kind", "ClusterIssuer", "kind of that issuer (ClusterIssuer or Issuer)")
	flag.Parse()
	if *showVersion {
		fmt.Println(version.String())
		return
	}
	gw.Namespace = *namespace
	wl.MinReplicas, wl.MaxReplicas = clamp32(*minRep), clamp32(*maxRep)
	// Previews sleep only once their pods report no pending work (WP-16).
	wl.Inflight = workload.InflightProbe{}
	if *netpol {
		wl.Network = &workload.NetworkRules{IngressNamespaces: split(*ingressNS), BlockedCIDRs: split(*blocked)}
	}
	logger := logr.FromSlogHandler(slog.NewJSONHandler(os.Stderr, nil))
	ctrl.SetLogger(logger)
	// Pre-deploy output goes to object storage (logs/pre-<release>.txt);
	// without PLOYD_S3_ENDPOINT only its end is kept, in the event.
	if s3, ok := objstore.FromEnv(); ok {
		pre.Logs = s3
		wl.Bundles = s3
		sq := &wl.NodeServer.SQLite
		sq.Endpoint, sq.Bucket, sq.Region, sq.AccessKey, sq.SecretKey = s3.Endpoint, s3.Bucket, s3.Region, s3.AccessKey, s3.SecretKey
	}
	wl.NodeServer.SQLite.EgressCIDRs = split(*sqliteEgress)
	dbc := operator.DBCheckConfig{Image: *dbImage, DenyCIDRs: split(*blocked)}
	if err := run(logger, *metricsAddr, *probeAddr, *leaderElect, *keyDir, *applyCRDs,
		operator.Config{Gateway: gw, KeepReleases: *keep, Workloads: wl, PreDeploy: pre, DBCheck: dbc, AlertRules: alerts,
			CommandJobs: operator.CommandJobConfig{SQLiteExecImage: wl.NodeServer.SQLite.GuardImage}}); err != nil {
		logger.Error(err, "ployd-operator stopped")
		os.Exit(1)
	}
}

func run(logger logr.Logger, metricsAddr, probeAddr string, leaderElect bool, keyDir string, applyCRDs bool, cfg operator.Config) error {
	ctx := ctrl.SetupSignalHandler()
	url := os.Getenv("PLOYD_DATABASE_URL")
	if url == "" {
		return errors.New("PLOYD_DATABASE_URL is not set")
	}
	if applyCRDs {
		c, err := client.New(ctrl.GetConfigOrDie(), client.Options{Scheme: crds.Scheme()})
		if err != nil {
			return err
		}
		if err := crds.Apply(ctx, c, ploydchart.CRDs, "crds", nil); err != nil {
			return err
		}
	}
	// The install key decrypts env vars into each server app's runtime
	// Secret. Without it SPAs still deploy; a server app with env vars
	// fails to reconcile until the key is mounted.
	var env *envelope.Envelope
	if keys, err := envelope.KeysFromDir(keyDir); err == nil {
		env = envelope.NewLocal(keys)
	} else {
		logger.Info("no install key: server apps with env vars cannot deploy", "dir", keyDir, "err", err.Error())
	}
	store, err := waitForSchema(ctx, logger, url, env)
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
func waitForSchema(ctx context.Context, logger logr.Logger, url string, env *envelope.Envelope) (*operator.Store, error) {
	for {
		s, err := db.Open(ctx, url, env)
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

// split parses a comma-separated flag, dropping empty items.
func split(v string) []string {
	var out []string
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// clamp32 converts a replica flag, capped to what a Deployment takes.
func clamp32(n int) int32 { return int32(max(0, min(n, 1<<20))) } //nolint:gosec // bounded above
