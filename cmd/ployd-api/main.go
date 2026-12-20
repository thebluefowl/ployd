// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Command ployd-api is the Ployd control-plane API server: the REST API
// (contracts/openapi.yaml) on --addr, and the edge control stream
// (contracts/edge.proto, WP-03 d) on PLOYD_GRPC_ADDR.
//
// It runs the Postgres migrations at start (only ployd-api migrates; forward
// only, and it refuses a database newer than the binary). With --migrate it
// runs them and exits: the chart's pre-upgrade hook Job (WP-33).
// Configuration is read from the environment; see config.go.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/thebluefowl/ployd/internal/alerting"
	"github.com/thebluefowl/ployd/internal/apiserver"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/domains"
	edgev1 "github.com/thebluefowl/ployd/internal/edge/v1"
	"github.com/thebluefowl/ployd/internal/egress"
	"github.com/thebluefowl/ployd/internal/jobs"
	"github.com/thebluefowl/ployd/internal/oidc"
	"github.com/thebluefowl/ployd/internal/previews"
	"github.com/thebluefowl/ployd/internal/version"
	"github.com/thebluefowl/ployd/internal/workflows"
	"github.com/thebluefowl/ployd/migrations"
)

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	showVersion := flag.Bool("version", false, "print the version and exit")
	migrateOnly := flag.Bool("migrate", false, "run the Postgres migrations and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version.String())
		return
	}
	if *migrateOnly {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		url := os.Getenv("PLOYD_DATABASE_URL")
		if url == "" {
			slog.Error("PLOYD_DATABASE_URL is not set")
			os.Exit(1)
		}
		if err := migrateWithRetry(ctx, url, slog.Default()); err != nil {
			slog.Error("migrate failed", "err", err)
			os.Exit(1)
		}
		slog.Info("migrations applied", "version", version.String())
		return
	}
	if err := run(*addr); err != nil {
		slog.Error("ployd-api stopped", "err", err)
		os.Exit(1)
	}
}

func run(addr string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log := slog.Default()
	cfg, err := configFromEnv(os.Getenv)
	if err != nil {
		return err
	}
	if err := migrateWithRetry(ctx, cfg.DatabaseURL, log); err != nil {
		return err
	}
	env, err := cfg.envelope()
	if err != nil {
		return err
	}
	if env == nil {
		log.Warn("no install key: env var values cannot be stored", "dir", cfg.InstallKeyDir)
	}
	store, err := db.Open(ctx, cfg.DatabaseURL, env)
	if err != nil {
		return err
	}
	defer store.Close()
	gh, err := apiserver.NewGitHub(cfg.GitHub)
	if err != nil {
		return err
	}
	install, err := cfg.install(log)
	if err != nil {
		return err
	}
	var runner *jobs.Runner
	var wfEngine *workflows.Engine
	var wfRegistry *workflows.Registry
	wfHTTP := egress.NewHTTPClient(egress.New(egress.Policy{}), egress.ClientOptions{})
	if !cfg.JobsOff {
		if err := jobs.Migrate(ctx, store); err != nil {
			return fmt.Errorf("river migrations: %w", err)
		}
		runner = &jobs.Runner{Store: store, Target: jobs.ServiceTargets(store, nil), Log: log.With("component", "jobs")}
		// Workflows (WP-25 a) run on the jobs scheduler's River client; the
		// http and slack steps go through the egress guard.
		wfRegistry = workflows.NewRegistry(wfHTTP)
		wfEngine = workflows.New(workflows.Config{Store: store, Log: log.With("component", "workflows"), Registry: wfRegistry})
	}
	deps := streamDeps{Store: store, Install: install, Logger: log, GRPCAddr: cfg.GRPCAddr,
		EdgeToken: cfg.EdgeToken, BuilderURL: cfg.BuilderURL, S3: cfg.S3, PublicURL: cfg.PublicURL}
	apiCfg := apiserver.Config{Store: store, GitHub: gh, Install: install, Streams: newStreams(deps),
		WebhookSecret: cfg.WebhookSecret, PublicURL: cfg.PublicURL, InsecureCookies: cfg.InsecureCookies, Logger: log,
		DomainTarget: cfg.DomainTarget, DomainResolver: domains.NewResolver(cfg.DomainNameserver)}
	// Preview access tokens and share links (WP-12) are signed with a key
	// kept in Postgres, sealed with the install key.
	if env != nil {
		signer, err := previews.LoadSigner(ctx, store)
		if err != nil {
			return fmt.Errorf("preview signing key: %w", err)
		}
		apiCfg.Signer = signer
		deps.AccessKeys = []*edgev1.AccessKey{signer.AccessKey()}
	} else {
		log.Warn("no install key: protected previews cannot be opened (no signing key)")
	}
	if runner != nil {
		apiCfg.Jobs = runner
		apiCfg.Workflows = wfEngine
	}
	if apiCfg.Logs, err = cfg.logs(); err != nil {
		return err
	}
	if apiCfg.Metrics, err = cfg.metrics(); err != nil {
		return err
	}
	if apiCfg.QuotaUsed, err = cfg.quotaUsed(); err != nil {
		return err
	}
	// Alert notifications go through the outbound guard: webhook and Slack
	// URLs are what users typed (WP-20 b).
	apiCfg.EmailChannels = cfg.SMTP.Addr != ""
	if cfg.AlertToken != "" {
		apiCfg.Alerts = &alerting.Receiver{Store: store, Token: cfg.AlertToken, Log: log.With("component", "alerts"),
			Notify: &alerting.Notifier{
				HTTP: egress.NewHTTPClient(egress.New(egress.Policy{}), egress.ClientOptions{MaxRedirects: -1, Timeout: 15 * time.Second}),
				SMTP: cfg.SMTP}}
	} else {
		log.Info("PLOYD_ALERT_TOKEN is not set: the alert receiver is off")
	}
	if cfg.OIDC != nil {
		if apiCfg.OIDC, err = oidc.New(*cfg.OIDC); err != nil {
			return err
		}
	}
	api, err := apiserver.New(apiCfg)
	if err != nil {
		return err
	}
	deps.PreviewSettings = api.PreviewSettings
	if wfRegistry != nil {
		wfRegistry.Configure(workflows.Integrations{
			Notifier: &alerting.Notifier{HTTP: wfHTTP, SMTP: cfg.SMTP},
			Platform: api.WorkflowPlatform(), GitHub: api.WorkflowGitHub()})
	}
	if cfg.BootstrapToken != "" {
		if err := api.Bootstrap(ctx, cfg.BootstrapToken, cfg.BootstrapLogin); err != nil {
			return fmt.Errorf("dev bootstrap: %w", err)
		}
		log.Warn("PLOYD_DEV_BOOTSTRAP_TOKEN is set: a platform-admin token exists (development only)",
			"login", cfg.BootstrapLogin)
	}

	// The scheduler (and its River client) exists before the API serves, so
	// a workflow started by a request can enqueue.
	var sched *jobs.Scheduler
	if runner != nil {
		if sched, err = jobs.New(jobs.Config{Store: store, Runner: runner, HistoryDays: cfg.JobHistoryDays,
			HistoryDaysOf: apiserver.JobRunsRetentionDays(install), ImportOnStart: true, Register: wfEngine.Register,
			Log: log.With("component", "jobs")}); err != nil {
			return err
		}
		wfEngine.SetClient(sched.Client())
	}

	srv := &http.Server{Addr: addr, Handler: handler(api.Handler(), store.Pool.Ping), ReadHeaderTimeout: 5 * time.Second,
		// Reads only: net/http clears the read deadline once a handler runs, so SSE streams are not cut; no WriteTimeout.
		ReadTimeout: time.Minute, IdleTimeout: 2 * time.Minute}
	errc := make(chan error, 4)
	go func() {
		log.Info("ployd-api listening", "addr", addr, "version", version.String())
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	go func() {
		if err := startEdge(ctx, deps); err != nil {
			errc <- fmt.Errorf("edge control server: %w", err)
		}
	}()
	go func() { _ = sweepSessions(ctx, store, log) }()
	go sweepPreviews(ctx, store, api.PreviewSettings, log)
	if pg := apiserver.PreviewGitHub(gh); pg != nil {
		n := &previews.Notifier{Store: store, GitHub: pg, Logger: log.With("component", "preview-notifier")}
		go func() { _ = n.Run(ctx) }()
	}
	// WP-17: every custom domain's DNS and TXT check, each minute.
	go api.DomainChecker().Run(ctx, cfg.DomainInterval)
	if sched != nil {
		go func() {
			if err := sched.Run(ctx); err != nil {
				errc <- fmt.Errorf("job scheduler: %w", err)
			}
		}()
		go func() {
			if err := wfEngine.Run(ctx); err != nil {
				errc <- fmt.Errorf("workflow engine: %w", err)
			}
		}()
	}
	var runErr error
	select {
	case runErr = <-errc:
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdown); err != nil && runErr == nil {
		runErr = err
	}
	return runErr
}

// migrateWithRetry runs the migrations, waiting for Postgres to come up.
func migrateWithRetry(ctx context.Context, url string, log *slog.Logger) error {
	for attempt := 1; ; attempt++ {
		err := migrations.Up(ctx, url)
		if err == nil {
			return nil
		}
		if attempt >= 30 || errors.Is(err, migrations.ErrDatabaseNewer) {
			return err
		}
		log.Warn("migrations failed; retrying", "attempt", attempt, "err", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// sweepSessions deletes expired sessions hourly.
func sweepSessions(ctx context.Context, store *db.Store, log *slog.Logger) error {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			if _, err := store.Sessions().DeleteExpired(ctx, time.Now()); err != nil {
				log.Warn("session sweep failed", "err", err)
			}
		}
	}
}

// sweepPreviews puts idle previews to sleep, deletes inactive ones and
// wakes queued ones every minute (internal/previews.Sweep).
func sweepPreviews(ctx context.Context, store *db.Store, settings func(context.Context) previews.Settings, log *slog.Logger) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			res, err := previews.Sweep(ctx, store, settings(ctx), time.Now())
			if err != nil {
				log.Warn("preview sweep failed", "err", err)
				continue
			}
			if len(res.Slept)+len(res.Deleted) > 0 {
				log.Info("preview sweep", "slept", len(res.Slept), "deleted", len(res.Deleted))
			}
		}
	}
}

// handler serves the API under /api/v1 plus health endpoints; ready asks
// Postgres.
func handler(api http.Handler, ready func(context.Context) error) http.Handler {
	m := http.NewServeMux()
	ok := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok\n"))
	}
	m.HandleFunc("GET /healthz", ok)
	m.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if ready != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			defer cancel()
			if err := ready(ctx); err != nil {
				http.Error(w, "database unavailable", http.StatusServiceUnavailable)
				return
			}
		}
		ok(w, r)
	})
	m.HandleFunc("GET /version", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, "{\"version\":%q,\"commit\":%q}\n", version.Version, version.Commit)
	})
	if api != nil {
		m.Handle(apiserver.BasePath+"/", api)
		m.Handle("POST "+apiserver.HookPath, api) // hooks.<main domain>/w/<id>
		// Prometheus's alerts (WP-20 b); the API serves it only with a token.
		m.Handle("POST "+alerting.ReceiverPath, api)
	}
	return m
}
