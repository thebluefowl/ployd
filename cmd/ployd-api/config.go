// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/alerting"
	"github.com/thebluefowl/ployd/internal/apiserver"
	"github.com/thebluefowl/ployd/internal/crypto/envelope"
	"github.com/thebluefowl/ployd/internal/domains"
	"github.com/thebluefowl/ployd/internal/metricsq"
	"github.com/thebluefowl/ployd/internal/obsauth"
	"github.com/thebluefowl/ployd/internal/oidc"
	"github.com/thebluefowl/ployd/internal/runtimelogs"
)

// s3Config is the object storage the edge control server writes
// routes/current.json to (wave-4 conventions).
type s3Config struct {
	Endpoint string // PLOYD_S3_ENDPOINT
	Bucket   string // PLOYD_S3_BUCKET, default "ployd"
	Region   string // PLOYD_S3_REGION, default "us-east-1"
	// AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY are read by the S3 client.
}

// config is ployd-api's environment.
type config struct {
	DatabaseURL     string // PLOYD_DATABASE_URL (required)
	InstallKeyDir   string // PLOYD_INSTALL_KEY_DIR, default /var/run/ployd/install-key
	PublicURL       string // PLOYD_PUBLIC_URL, e.g. https://ployd.example.com
	InsecureCookies bool   // PLOYD_INSECURE_COOKIES=true (plain-HTTP dev only)
	WebhookSecret   string // PLOYD_GITHUB_WEBHOOK_SECRET
	GitHub          apiserver.GitHubConfig
	// InstallSource is "kubernetes" (the PloydConfig CR "ployd"; default
	// when running in a cluster) or "env" (PLOYD_MAIN_DOMAIN,
	// PLOYD_PLATFORM_ADMINS; default outside a cluster).
	InstallSource  string // PLOYD_INSTALL_CONFIG
	MainDomain     string // PLOYD_MAIN_DOMAIN (env source only)
	PlatformAdmins []string
	BootstrapToken string // PLOYD_DEV_BOOTSTRAP_TOKEN (dev only)
	BootstrapLogin string // PLOYD_DEV_BOOTSTRAP_LOGIN, default ployd-dev-admin
	GRPCAddr       string // PLOYD_GRPC_ADDR, default :9090
	EdgeToken      string // PLOYD_EDGE_TOKEN
	BuilderURL     string // PLOYD_BUILDER_URL, default http://ployd-build.ployd-system:8080
	S3             s3Config
	// Jobs is the HTTP job scheduler (WP-19a): PLOYD_JOBS=off disables it,
	// PLOYD_JOB_HISTORY_DAYS is how long run history is kept (default 30).
	JobsOff        bool
	JobHistoryDays int
	// OIDC sign-in (WP-18a; chart values signIn.oidc): PLOYD_OIDC_ISSUER,
	// PLOYD_OIDC_CLIENT_ID, PLOYD_OIDC_CLIENT_SECRET, PLOYD_OIDC_SCOPES
	// (comma-separated), PLOYD_OIDC_GROUPS_CLAIM, PLOYD_OIDC_DISPLAY_NAME,
	// PLOYD_OIDC_TEAM_MAPPING (JSON list of {group, team, role}). Off
	// without an issuer.
	OIDC *oidc.Config
	// Custom domains (WP-17): where they must point (PLOYD_DOMAINS_TARGET,
	// default cname.<main-domain>; PLOYD_DOMAINS_ADDRESSES, comma-separated
	// gateway IPs), the DNS server the check asks (PLOYD_DOMAINS_NAMESERVER,
	// host:port; empty: the system's) and how often (PLOYD_DOMAINS_INTERVAL,
	// default 1m).
	DomainTarget     domains.TargetConfig
	DomainNameserver string
	DomainInterval   time.Duration
	// Runtime logs (WP-20 a): PLOYD_OBSERVABILITY_LEVEL (off, lite, full,
	// external) and PLOYD_LOKI_URL (empty: read pod logs from the
	// Kubernetes API).
	ObservabilityLevel, LokiURL string
	// Metrics and alerts (WP-20 b): PLOYD_PROMETHEUS_URL (empty: current pod
	// usage from metrics-server) and the mail server of email channels,
	// PLOYD_SMTP_ADDR (host:port; empty turns email channels off),
	// PLOYD_SMTP_FROM, PLOYD_SMTP_USERNAME, PLOYD_SMTP_PASSWORD.
	PrometheusURL string
	// AlertToken (PLOYD_ALERT_TOKEN) is the bearer token of the alert
	// receiver; empty leaves the receiver off.
	AlertToken string
	SMTP       alerting.SMTP
}

func configFromEnv(get func(string) string) (config, error) {
	or := func(k, def string) string {
		if v := get(k); v != "" {
			return v
		}
		return def
	}
	c := config{
		DatabaseURL:     get("PLOYD_DATABASE_URL"),
		InstallKeyDir:   or("PLOYD_INSTALL_KEY_DIR", "/var/run/ployd/install-key"),
		PublicURL:       get("PLOYD_PUBLIC_URL"),
		InsecureCookies: get("PLOYD_INSECURE_COOKIES") == "true",
		WebhookSecret:   get("PLOYD_GITHUB_WEBHOOK_SECRET"),
		GitHub: apiserver.GitHubConfig{
			APIURL:        or("PLOYD_GITHUB_API_URL", "https://api.github.com"),
			WebURL:        or("PLOYD_GITHUB_OAUTH_URL", "https://github.com"),
			PrivateKeyPEM: []byte(get("PLOYD_GITHUB_APP_PRIVATE_KEY")),
			ClientID:      get("PLOYD_GITHUB_CLIENT_ID"),
			ClientSecret:  get("PLOYD_GITHUB_CLIENT_SECRET"),
		},
		InstallSource:  get("PLOYD_INSTALL_CONFIG"),
		MainDomain:     strings.ToLower(get("PLOYD_MAIN_DOMAIN")),
		BootstrapToken: get("PLOYD_DEV_BOOTSTRAP_TOKEN"),
		BootstrapLogin: or("PLOYD_DEV_BOOTSTRAP_LOGIN", "ployd-dev-admin"),
		GRPCAddr:       or("PLOYD_GRPC_ADDR", ":9090"),
		EdgeToken:      get("PLOYD_EDGE_TOKEN"),
		BuilderURL:     or("PLOYD_BUILDER_URL", "http://ployd-build.ployd-system:8080"),
		S3: s3Config{Endpoint: get("PLOYD_S3_ENDPOINT"), Bucket: or("PLOYD_S3_BUCKET", "ployd"),
			Region: or("PLOYD_S3_REGION", "us-east-1")},
	}
	c.ObservabilityLevel, c.LokiURL = or("PLOYD_OBSERVABILITY_LEVEL", "off"), get("PLOYD_LOKI_URL")
	c.PrometheusURL, c.AlertToken = get("PLOYD_PROMETHEUS_URL"), get("PLOYD_ALERT_TOKEN")
	c.SMTP = alerting.SMTP{Addr: get("PLOYD_SMTP_ADDR"), From: or("PLOYD_SMTP_FROM", "ployd@localhost"),
		Username: get("PLOYD_SMTP_USERNAME"), Password: get("PLOYD_SMTP_PASSWORD")}
	c.JobsOff = get("PLOYD_JOBS") == "off"
	if v := get("PLOYD_JOB_HISTORY_DAYS"); v != "" {
		d, err := strconv.Atoi(v)
		if err != nil || d < 1 {
			return c, fmt.Errorf("PLOYD_JOB_HISTORY_DAYS must be a whole number of days, at least 1, not %q", v)
		}
		c.JobHistoryDays = d
	}
	c.DomainTarget.CNAME = get("PLOYD_DOMAINS_TARGET")
	for _, a := range strings.Split(get("PLOYD_DOMAINS_ADDRESSES"), ",") {
		if a = strings.TrimSpace(a); a != "" {
			c.DomainTarget.Addresses = append(c.DomainTarget.Addresses, a)
		}
	}
	c.DomainNameserver = get("PLOYD_DOMAINS_NAMESERVER")
	if v := get("PLOYD_DOMAINS_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < time.Second {
			return c, fmt.Errorf("PLOYD_DOMAINS_INTERVAL must be a duration of at least 1s, not %q", v)
		}
		c.DomainInterval = d
	}
	for _, a := range strings.Split(get("PLOYD_PLATFORM_ADMINS"), ",") {
		if a = strings.TrimSpace(a); a != "" {
			c.PlatformAdmins = append(c.PlatformAdmins, a)
		}
	}
	if c.DatabaseURL == "" {
		return c, errors.New("PLOYD_DATABASE_URL is required")
	}
	if iss := get("PLOYD_OIDC_ISSUER"); iss != "" {
		o := &oidc.Config{Issuer: iss, ClientID: get("PLOYD_OIDC_CLIENT_ID"),
			ClientSecret: get("PLOYD_OIDC_CLIENT_SECRET"), GroupsClaim: get("PLOYD_OIDC_GROUPS_CLAIM"),
			DisplayName: get("PLOYD_OIDC_DISPLAY_NAME")}
		for _, sc := range strings.Split(get("PLOYD_OIDC_SCOPES"), ",") {
			if sc = strings.TrimSpace(sc); sc != "" {
				o.Scopes = append(o.Scopes, sc)
			}
		}
		if o.ClientID == "" {
			return c, errors.New("PLOYD_OIDC_CLIENT_ID is required with PLOYD_OIDC_ISSUER")
		}
		m, err := oidc.ParseMapping(get("PLOYD_OIDC_TEAM_MAPPING"))
		if err != nil {
			return c, fmt.Errorf("PLOYD_OIDC_TEAM_MAPPING: %w", err)
		}
		o.TeamMapping = m
		c.OIDC = o
	}
	if v := get("PLOYD_GITHUB_APP_ID"); v != "" {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return c, fmt.Errorf("PLOYD_GITHUB_APP_ID: %w", err)
		}
		c.GitHub.AppID = id
	}
	switch c.InstallSource {
	case "", "kubernetes", "env":
	default:
		return c, fmt.Errorf("PLOYD_INSTALL_CONFIG must be kubernetes or env, not %q", c.InstallSource)
	}
	return c, nil
}

// envelope opens the install key directory; a missing directory gives a
// nil envelope (secret columns then fail with db.ErrNoKeys).
func (c config) envelope() (*envelope.Envelope, error) {
	if _, err := os.Stat(c.InstallKeyDir); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	keys, err := envelope.KeysFromDir(c.InstallKeyDir)
	if err != nil {
		return nil, err
	}
	return envelope.NewLocal(keys), nil
}

// install returns where the PloydConfig spec comes from.
func (c config) install(log *slog.Logger) (apiserver.InstallConfig, error) {
	source := c.InstallSource
	rc, inClusterErr := rest.InClusterConfig()
	if source == "" {
		source = "env"
		if inClusterErr == nil {
			source = "kubernetes"
		}
	}
	if source == "env" {
		log.Info("install config from the environment", "mainDomain", c.MainDomain)
		return apiserver.NewStaticInstall(apiserver.InstallInfo{MainDomain: c.MainDomain,
			PlatformAdmins: c.PlatformAdmins}), nil
	}
	if inClusterErr != nil {
		return nil, fmt.Errorf("PLOYD_INSTALL_CONFIG=kubernetes outside a cluster: %w", inClusterErr)
	}
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	cl, err := client.New(rc, client.Options{Scheme: scheme})
	if err != nil {
		return nil, err
	}
	return &apiserver.KubeInstall{Client: cl}, nil
}

// logs returns where runtime logs are read from: Loki, else the Kubernetes
// API; nil outside a cluster (the endpoints answer 501).
func (c config) logs() (runtimelogs.Source, error) {
	var kube kubernetes.Interface
	if rc, err := rest.InClusterConfig(); err == nil {
		if kube, err = kubernetes.NewForConfig(rc); err != nil {
			return nil, err
		}
	}
	auth, err := obsauth.FromEnv(os.Getenv)
	if err != nil {
		return nil, err
	}
	src := runtimelogs.New(c.ObservabilityLevel, c.LokiURL, kube, auth.Client(30*time.Second))
	if l, ok := src.(*runtimelogs.Loki); ok {
		l.Auth = auth
	}
	return src, nil
}

// metrics returns where metrics are read from: Prometheus, else metrics-server
// through the Kubernetes API; nil outside a cluster (the endpoints answer 501).
func (c config) metrics() (metricsq.Source, error) {
	var kube kubernetes.Interface
	if rc, err := rest.InClusterConfig(); err == nil {
		if kube, err = kubernetes.NewForConfig(rc); err != nil {
			return nil, err
		}
	}
	return metricsq.New(c.ObservabilityLevel, c.PrometheusURL, kube, nil), nil
}

// quotaUsed reads what a team namespace's ResourceQuotas report in use (the
// usage page's storage and pods); nil outside a cluster.
func (c config) quotaUsed() (func(context.Context, string) (map[string]string, error), error) {
	rc, err := rest.InClusterConfig()
	if err != nil {
		return nil, nil //nolint:nilerr // not in a cluster: the usage page says so
	}
	kube, err := kubernetes.NewForConfig(rc)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, namespace string) (map[string]string, error) {
		list, err := kube.CoreV1().ResourceQuotas(namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, err
		}
		used := map[string]string{}
		for _, q := range list.Items {
			for name, v := range q.Status.Used {
				used[string(name)] = v.String()
			}
		}
		return used, nil
	}, nil
}
