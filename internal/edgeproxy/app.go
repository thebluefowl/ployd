// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/thebluefowl/ployd/internal/build/objstore"
	"github.com/thebluefowl/ployd/internal/egress"
	"github.com/thebluefowl/ployd/internal/version"
)

// AppConfig is everything ployd-edge reads from its environment.
type AppConfig struct {
	Addr             string
	MetricsAddr      string
	APIURL           string
	Token            string
	ReplicaID        string
	StateDir         string
	MemoryCacheBytes int
	DiskCacheBytes   int64
	S3Endpoint       string
	S3Bucket         string
	S3Region         string
	ClusterCIDRs     []netip.Prefix
	EgressAllowHosts []string
	// GeoIPDB is PLOYD_EDGE_GEOIP_DB: a MaxMind-format country database.
	GeoIPDB string
	// WakeQueue is PLOYD_EDGE_WAKE_QUEUE: requests held per replica while
	// previews wake (default 1000).
	WakeQueue int
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func envList(name string) []string {
	var out []string
	for s := range strings.SplitSeq(os.Getenv(name), ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// ConfigFromEnv reads the configuration; the variables, defaults and error
// cases are the Rust ployd-edge's.
func ConfigFromEnv() (*AppConfig, error) {
	mb := func(name string, def uint64) (uint64, error) {
		n, err := strconv.ParseUint(envOr(name, strconv.FormatUint(def, 10)), 10, 64)
		if err != nil || n > 1<<43 {
			return 0, fmt.Errorf("%s must be a number of MiB", name)
		}
		return n << 20, nil
	}
	c := &AppConfig{
		Addr:             envOr("PLOYD_EDGE_ADDR", "0.0.0.0:8080"),
		MetricsAddr:      envOr("PLOYD_EDGE_METRICS_ADDR", "0.0.0.0:9091"),
		APIURL:           envOr("PLOYD_API_GRPC", "http://ployd-api.ployd-system:9090"),
		Token:            os.Getenv("PLOYD_EDGE_TOKEN"),
		ReplicaID:        envOr("PLOYD_EDGE_REPLICA_ID", envOr("HOSTNAME", "ployd-edge")),
		StateDir:         envOr("PLOYD_EDGE_STATE_DIR", "/var/lib/ployd-edge"),
		S3Endpoint:       os.Getenv("PLOYD_S3_ENDPOINT"),
		S3Bucket:         envOr("PLOYD_S3_BUCKET", "ployd"),
		S3Region:         envOr("PLOYD_S3_REGION", "us-east-1"),
		EgressAllowHosts: envList("PLOYD_EDGE_EGRESS_ALLOW_HOSTS"),
		GeoIPDB:          os.Getenv("PLOYD_EDGE_GEOIP_DB"),
	}
	for _, a := range []struct{ name, val string }{{"PLOYD_EDGE_ADDR", c.Addr}, {"PLOYD_EDGE_METRICS_ADDR", c.MetricsAddr}} {
		if _, err := netip.ParseAddrPort(a.val); err != nil {
			return nil, fmt.Errorf("%s: %w", a.name, err)
		}
	}
	mem, err := mb("PLOYD_EDGE_MEMORY_CACHE_MB", 256)
	if err != nil {
		return nil, err
	}
	c.MemoryCacheBytes = int(mem) //nolint:gosec // bounded by mb
	disk, err := mb("PLOYD_EDGE_DISK_CACHE_MB", 2048)
	if err != nil {
		return nil, err
	}
	c.DiskCacheBytes = int64(disk) //nolint:gosec // bounded by mb
	for _, s := range envList("PLOYD_EDGE_CLUSTER_CIDRS") {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return nil, fmt.Errorf("PLOYD_EDGE_CLUSTER_CIDRS: bad CIDR %q", s)
		}
		c.ClusterCIDRs = append(c.ClusterCIDRs, p)
	}
	if c.WakeQueue, err = strconv.Atoi(envOr("PLOYD_EDGE_WAKE_QUEUE", strconv.Itoa(DefaultWakeQueue))); err != nil || c.WakeQueue < 0 {
		return nil, errors.New("PLOYD_EDGE_WAKE_QUEUE must be a number")
	}
	return c, nil
}

// Store is the S3-compatible store (path-style; credentials from AWS_*).
// Without PLOYD_S3_ENDPOINT it is AWS S3 in the configured region.
func (c *AppConfig) Store() *objstore.S3 {
	ep := c.S3Endpoint
	if ep == "" {
		ep = "https://s3." + c.S3Region + ".amazonaws.com"
	}
	return &objstore.S3{
		Endpoint:  ep,
		Bucket:    c.S3Bucket,
		Region:    c.S3Region,
		AccessKey: os.Getenv("AWS_ACCESS_KEY_ID"),
		SecretKey: os.Getenv("AWS_SECRET_ACCESS_KEY"),
		HTTP:      &http.Client{Timeout: 5 * time.Minute},
	}
}

// Guard is the outbound guard for proxy rewrites.
func (c *AppConfig) Guard() *egress.Guard {
	return egress.New(egress.Policy{ClusterCIDRs: c.ClusterCIDRs, AllowHosts: c.EgressAllowHosts})
}

// AdminHandler serves /metrics, /healthz and /readyz.
func (e *Edge) AdminHandler() http.Handler {
	metrics := promhttp.HandlerFor(e.Metrics.Registry(), promhttp.HandlerOpts{})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/metrics":
			metrics.ServeHTTP(w, r)
		case r.URL.Path == "/healthz":
			_, _ = w.Write([]byte("ok\n"))
		case r.URL.Path == "/readyz" && e.Metrics.ready.Load():
			_, _ = w.Write([]byte("ready\n"))
		case r.URL.Path == "/readyz":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("no route map loaded yet\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("not found\n"))
		}
	})
}

// NewHTTPServer is the listener's server: HTTP/1.1 and HTTP/2 over cleartext
// (the Rust edge's hyper "auto" builder speaks both, and the Gateway may use
// h2 prior knowledge). There is no read or write timeout: request and
// response bodies stream (uploads to proxied rewrites, previews held while
// they wake); slow headers and idle connections are bounded.
func NewHTTPServer(h http.Handler) *http.Server {
	var p http.Protocols
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true)
	return &http.Server{
		Handler:           h,
		Protocols:         &p,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          log.New(os.Stderr, "ployd-edge: http: ", 0),
	}
}

// Serve serves e on ln until ctx ends, then lets open connections finish
// (up to 25 s).
func (e *Edge) Serve(ctx context.Context, ln net.Listener) error {
	return serveUntil(ctx, NewHTTPServer(e), ln)
}

func serveUntil(ctx context.Context, srv *http.Server, ln net.Listener) error {
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		_ = srv.Close()
	}
	return nil
}

// Run is the `serve` command: runs until ctx ends (SIGTERM or Ctrl-C in
// the command).
func Run(ctx context.Context, cfg *AppConfig) error {
	store := cfg.Store()
	e, err := New(ctx, Config{
		Store:       store,
		StateDir:    cfg.StateDir,
		MemoryBytes: cfg.MemoryCacheBytes,
		Guard:       cfg.Guard(),
		Geo:         OpenGeo(cfg.GeoIPDB),
		WakeQueue:   cfg.WakeQueue,
	})
	if err != nil {
		return err
	}
	defer e.Close()
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.Addr)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", cfg.Addr, err)
	}
	adminLn, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.MetricsAddr)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", cfg.MetricsAddr, err)
	}
	log.Printf("ployd-edge %s serving on %s, metrics on %s", version.Version, cfg.Addr, cfg.MetricsAddr)
	admin := &http.Server{Handler: e.AdminHandler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = admin.Serve(adminLn) }()
	defer func() { _ = admin.Close() }()
	if cfg.Token == "" {
		log.Printf("PLOYD_EDGE_TOKEN is not set: not connecting to ployd-api")
	} else {
		go e.RunControl(ctx, ControlConfig{URL: cfg.APIURL, Token: cfg.Token, ReplicaID: cfg.ReplicaID})
	}
	go e.PollStore(ctx)
	go func() {
		for {
			e.Content.TrimDisk(cfg.DiskCacheBytes)
			select {
			case <-time.After(time.Minute):
			case <-ctx.Done():
				return
			}
		}
	}()
	err = e.Serve(ctx, ln)
	log.Printf("stopped")
	return err
}
