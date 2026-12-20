// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Command ployd-build is Ployd's build scheduler: it consumes the build
// queue in Postgres, runs one pod per build in the builds namespace, and
// serves build logs on :8080 (GET /builds/{id}/logs?follow=1). See
// internal/build/scheduler.
//
// Configuration is by environment (the chart's build.yaml sets it):
//
//	PLOYD_DATABASE_URL            Postgres (ployd-api runs the migrations)
//	PLOYD_INSTALL_KEY_DIR         envelope keys, to read build-time env vars
//	                              (default /var/run/ployd/install-key)
//	PLOYD_GITHUB_API_URL          default https://api.github.com
//	PLOYD_GITHUB_APP_ID, PLOYD_GITHUB_APP_PRIVATE_KEY (PEM; or a path in
//	PLOYD_GITHUB_APP_PRIVATE_KEY_FILE)
//	PLOYD_S3_ENDPOINT, PLOYD_S3_BUCKET, PLOYD_S3_REGION,
//	AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY
//	PLOYD_BUILD_NAMESPACE         default ployd-builds
//	PLOYD_BUILDER_IMAGES          "24=repo/ployd-builder:tag[,22=...]"
//	PLOYD_BUILDER_IMAGE_DIGEST    the builder image digest (build key)
//	PLOYD_BUILD_CPU, PLOYD_BUILD_CPU_LIMIT, PLOYD_BUILD_TIMEOUT,
//	PLOYD_BUILD_MAX_CONCURRENT
//	PLOYD_BUILD_CACHE_TYPE        pvc (default), hostPath or emptyDir
//	PLOYD_BUILD_CACHE_STORAGE_CLASS, PLOYD_BUILD_CACHE_SIZE
//	PLOYD_BUILD_NODE_SELECTOR     "key=value,..." picks builder nodes
//	PLOYD_BUILD_TOLERATIONS       JSON list of tolerations
//	PLOYD_REGISTRY                server images: host[:port][/prefix] to push
//	                              to (empty refuses server builds)
//	PLOYD_REGISTRY_INSECURE       "true": push over plain HTTP (dev registry)
//	PLOYD_REGISTRY_PUSH_SECRET    dockerconfigjson Secret in the builds
//	                              namespace (external registry credentials)
//	PLOYD_TURBO_CACHE_ADDR        listen address of the Turborepo remote cache
//	                              (":8081"); empty: no cache
//	PLOYD_TURBO_CACHE_URL         where build pods reach it (TURBO_API)
//	PLOYD_BUILDKIT_IMAGE          rootless BuildKit sidecar image
//	PLOYD_RAILPACK_FRONTEND       Railpack BuildKit frontend image
//	POD_IP                        this replica's address (log proxying)
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"

	"github.com/thebluefowl/ployd/internal/build/objstore"
	"github.com/thebluefowl/ployd/internal/build/pods"
	"github.com/thebluefowl/ployd/internal/build/scheduler"
	"github.com/thebluefowl/ployd/internal/build/source"
	"github.com/thebluefowl/ployd/internal/build/turbocache"
	"github.com/thebluefowl/ployd/internal/crypto/envelope"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/version"
)

func main() {
	addr := flag.String("addr", ":8080", "listen address (health and build logs)")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version.String())
		return
	}
	if err := run(*addr); err != nil {
		slog.Error("ployd-build stopped", "err", err)
		os.Exit(1)
	}
}

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func run(addr string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	store, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer store.Close()

	appID, _ := strconv.ParseInt(os.Getenv("PLOYD_GITHUB_APP_ID"), 10, 64)
	pemKey := []byte(os.Getenv("PLOYD_GITHUB_APP_PRIVATE_KEY"))
	if f := os.Getenv("PLOYD_GITHUB_APP_PRIVATE_KEY_FILE"); len(pemKey) == 0 && f != "" {
		if pemKey, err = os.ReadFile(f); err != nil { //nolint:gosec // operator-supplied mount path
			return err
		}
	}
	key, err := source.ParsePrivateKey(pemKey)
	if err != nil {
		return fmt.Errorf("PLOYD_GITHUB_APP_PRIVATE_KEY: %w", err)
	}
	gh := &source.GitHub{APIURL: env("PLOYD_GITHUB_API_URL", "https://api.github.com"), AppID: appID, Key: key}

	var objects objstore.Store
	s3cfg := pods.S3{Region: env("PLOYD_S3_REGION", "us-east-1"), Bucket: env("PLOYD_S3_BUCKET", "ployd")}
	if s3, ok := objstore.FromEnv(); ok {
		objects = s3
		s3cfg = pods.S3{Endpoint: s3.Endpoint, Bucket: s3.Bucket, Region: s3.Region, AccessKey: s3.AccessKey, SecretKey: s3.SecretKey}
	}

	runner, err := kubeRunner()
	if err != nil {
		return err
	}
	_, port, _ := net.SplitHostPort(addr)
	if port == "" {
		port = "8080"
	}
	owner := net.JoinHostPort(env("POD_IP", "127.0.0.1"), port)
	timeout, _ := time.ParseDuration(env("PLOYD_BUILD_TIMEOUT", "30m"))
	maxc, _ := strconv.Atoi(env("PLOYD_BUILD_MAX_CONCURRENT", "4"))
	images := map[string]string{}
	for _, kv := range splitList(env("PLOYD_BUILDER_IMAGES", "24=ghcr.io/thebluefowl/ployd-builder:"+version.Version)) {
		if k, v, ok := strings.Cut(kv, "="); ok {
			images[k] = v
		}
	}
	var turboKey []byte
	if ks, err := envelope.KeysFromDir(env("PLOYD_INSTALL_KEY_DIR", "/var/run/ployd/install-key")); err == nil {
		_, turboKey, _ = ks.Current(ctx)
	}
	turboAddr := os.Getenv("PLOYD_TURBO_CACHE_ADDR")
	if turboAddr != "" && (objects == nil || len(turboKey) == 0) {
		slog.Warn("turbo cache needs object storage and the install key: off")
		turboAddr = ""
	}
	sched := scheduler.New(store, runner, gh, gh, objects, scheduler.Config{
		Owner: owner, Images: images, BaseImageDigest: os.Getenv("PLOYD_BUILDER_IMAGE_DIGEST"),
		BuilderVersion: version.String(), CPU: os.Getenv("PLOYD_BUILD_CPU"), CPULimit: os.Getenv("PLOYD_BUILD_CPU_LIMIT"),
		Timeout: timeout, MaxConcurrent: maxc, S3: s3cfg,
		Registry: os.Getenv("PLOYD_REGISTRY"), RegistryInsecure: os.Getenv("PLOYD_REGISTRY_INSECURE") == "true",
		RegistryAuthSecret: os.Getenv("PLOYD_REGISTRY_PUSH_SECRET"),
		ImageRegistries:    strings.FieldsFunc(os.Getenv("PLOYD_IMAGE_REGISTRIES"), func(r rune) bool { return r == ',' || r == ' ' }),
		ChartRegistries:    strings.FieldsFunc(os.Getenv("PLOYD_CHART_REGISTRIES"), func(r rune) bool { return r == ',' || r == ' ' }),
		TurboURL:           os.Getenv("PLOYD_TURBO_CACHE_URL"), TurboKey: turboKey,
	})

	srv := &http.Server{Addr: addr, Handler: sched.Handler(), ReadHeaderTimeout: 5 * time.Second}
	errc := make(chan error, 2)
	go func() { errc <- srv.ListenAndServe() }()
	go func() { errc <- sched.Run(ctx) }()
	if turboAddr != "" {
		// A separate port: build pods may reach it but not the log endpoint.
		cache := &http.Server{Addr: turboAddr, Handler: turbocache.Handler(objects, turboKey), ReadHeaderTimeout: 5 * time.Second}
		defer func() { _ = cache.Close() }()
		go func() { errc <- cache.ListenAndServe() }()
	}
	slog.Info("ployd-build running", "addr", addr, "owner", owner, "version", version.String())
	select {
	case err := <-errc:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdown)
	sched.Wait()
	return nil
}

// openStore connects to Postgres and waits until ployd-api has migrated
// the schema this binary needs (only the API migrates).
func openStore(ctx context.Context) (*db.Store, error) {
	url := os.Getenv("PLOYD_DATABASE_URL")
	if url == "" {
		return nil, errors.New("PLOYD_DATABASE_URL is not set")
	}
	var keys *envelope.Envelope
	if ks, err := envelope.KeysFromDir(env("PLOYD_INSTALL_KEY_DIR", "/var/run/ployd/install-key")); err == nil {
		keys = envelope.NewLocal(ks)
	} else {
		slog.Warn("no install key: builds with build-time env vars will fail", "err", err)
	}
	for {
		store, err := db.Open(ctx, url, keys)
		if err == nil {
			if _, err = store.Pool.Exec(ctx, `SELECT release_id, approval FROM builds LIMIT 0`); err == nil {
				return store, nil
			}
			store.Close()
		}
		slog.Info("waiting for the database schema", "err", err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func kubeRunner() (*pods.Kube, error) {
	rc, err := config.GetConfig()
	if err != nil {
		return nil, fmt.Errorf("kubernetes config: %w", err)
	}
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return nil, err
	}
	c, err := client.New(rc, client.Options{Scheme: scheme})
	if err != nil {
		return nil, err
	}
	cs, err := kubernetes.NewForConfig(rc)
	if err != nil {
		return nil, err
	}
	cfg := pods.Config{
		Namespace:         env("PLOYD_BUILD_NAMESPACE", "ployd-builds"),
		CacheType:         os.Getenv("PLOYD_BUILD_CACHE_TYPE"),
		CacheStorageClass: os.Getenv("PLOYD_BUILD_CACHE_STORAGE_CLASS"),
		CacheSize:         os.Getenv("PLOYD_BUILD_CACHE_SIZE"),
		ImagePullPolicy:   corev1.PullPolicy(os.Getenv("PLOYD_BUILDER_PULL_POLICY")),
		NodeSelector:      map[string]string{},
		BuildKitImage:     os.Getenv("PLOYD_BUILDKIT_IMAGE"),
		RailpackFrontend:  os.Getenv("PLOYD_RAILPACK_FRONTEND"),
	}
	for _, kv := range splitList(os.Getenv("PLOYD_BUILD_NODE_SELECTOR")) {
		if k, v, ok := strings.Cut(kv, "="); ok {
			cfg.NodeSelector[k] = v
		}
	}
	if t := os.Getenv("PLOYD_BUILD_TOLERATIONS"); t != "" {
		if err := json.Unmarshal([]byte(t), &cfg.Tolerations); err != nil {
			return nil, fmt.Errorf("PLOYD_BUILD_TOLERATIONS: %w", err)
		}
	}
	return &pods.Kube{Client: c, LogClient: cs.CoreV1(), Config: cfg}, nil
}
