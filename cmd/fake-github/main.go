// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Command fake-github runs the in-memory fake GitHub (internal/fakes/github)
// as a server, for the kind e2e suite. It serves the fixture repositories
// from test/fixtures (acme/vite-spa), with the App installed on them, a
// user who signs in through the OAuth flow without a consent screen, and
// the /__fake/* control endpoints; POST /__fake/push sends a signed push
// webhook for a branch's head to PLOYD_FAKE_WEBHOOK_URL.
//
// Configuration (environment):
//
//	PLOYD_FAKE_ADDR                listen address (default :8080)
//	PLOYD_FAKE_WEBHOOK_URL         where webhooks go (ployd-api's /api/v1/github/webhook)
//	PLOYD_FAKE_WEBHOOK_SECRET      signs them (X-Hub-Signature-256)
//	PLOYD_FAKE_APP_ID              the App's id (default 1001)
//	PLOYD_FAKE_APP_SLUG            the App's slug (default ployd-test)
//	PLOYD_FAKE_APP_PRIVATE_KEY     the App's private key (PEM), shared with ployd-api;
//	                               or PLOYD_FAKE_APP_PRIVATE_KEY_FILE. Default: generated.
//	PLOYD_FAKE_OAUTH_CLIENT_ID     OAuth app credentials (default: any client)
//	PLOYD_FAKE_OAUTH_CLIENT_SECRET
//	PLOYD_FAKE_USER                who signs in (default e2e-admin)
//	PLOYD_FAKE_USER_ORGS           comma-separated organisations of that user (default acme)
//
// It is a test tool: the control endpoints are not authenticated.
package main

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	fake "github.com/thebluefowl/ployd/internal/fakes/github"
	"github.com/thebluefowl/ployd/test/fixtures"
)

type config struct {
	addr          string
	webhookURL    string
	webhookSecret string
	appID         int64
	appSlug       string
	privateKeyPEM []byte
	clientID      string
	clientSecret  string
	user          string
	userOrgs      []string
}

func configFromEnv(getenv func(string) string) (config, error) {
	def := func(k, d string) string {
		if v := getenv(k); v != "" {
			return v
		}
		return d
	}
	c := config{
		addr:          def("PLOYD_FAKE_ADDR", ":8080"),
		webhookURL:    getenv("PLOYD_FAKE_WEBHOOK_URL"),
		webhookSecret: getenv("PLOYD_FAKE_WEBHOOK_SECRET"),
		appSlug:       def("PLOYD_FAKE_APP_SLUG", "ployd-test"),
		clientID:      getenv("PLOYD_FAKE_OAUTH_CLIENT_ID"),
		clientSecret:  getenv("PLOYD_FAKE_OAUTH_CLIENT_SECRET"),
		user:          def("PLOYD_FAKE_USER", "e2e-admin"),
	}
	id, err := strconv.ParseInt(def("PLOYD_FAKE_APP_ID", "1001"), 10, 64)
	if err != nil || id <= 0 {
		return c, fmt.Errorf("PLOYD_FAKE_APP_ID: %q is not a positive integer", getenv("PLOYD_FAKE_APP_ID"))
	}
	c.appID = id
	for o := range strings.SplitSeq(def("PLOYD_FAKE_USER_ORGS", "acme"), ",") {
		if o = strings.TrimSpace(o); o != "" {
			c.userOrgs = append(c.userOrgs, o)
		}
	}
	c.privateKeyPEM = []byte(getenv("PLOYD_FAKE_APP_PRIVATE_KEY"))
	if f := getenv("PLOYD_FAKE_APP_PRIVATE_KEY_FILE"); len(c.privateKeyPEM) == 0 && f != "" {
		if c.privateKeyPEM, err = os.ReadFile(f); err != nil { //nolint:gosec // operator-supplied path
			return c, fmt.Errorf("PLOYD_FAKE_APP_PRIVATE_KEY_FILE: %w", err)
		}
	}
	return c, nil
}

// parsePrivateKey reads an RSA key in PKCS#1 (what GitHub and Helm's
// genPrivateKey hand out) or PKCS#8 PEM.
func parsePrivateKey(b []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(b)
	if block == nil {
		return nil, errors.New("no PEM block")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("key is %T, not RSA", k)
	}
	return rk, nil
}

// start runs the fake on ln with the fixture repositories loaded.
func start(c config, ln net.Listener) (*fake.Server, error) {
	opts := fake.Options{
		AppID: c.appID, AppSlug: c.appSlug,
		WebhookURL: c.webhookURL, WebhookSecret: c.webhookSecret,
		OAuthClientID: c.clientID, OAuthClientSecret: c.clientSecret,
		Listener: ln, Control: true,
	}
	if len(c.privateKeyPEM) > 0 {
		k, err := parsePrivateKey(c.privateKeyPEM)
		if err != nil {
			return nil, fmt.Errorf("app private key: %w", err)
		}
		opts.PrivateKey = k
	}
	f := fake.New(opts)
	f.AddUser(fake.User{Login: c.user, Email: c.user + "@users.noreply.github.com", Orgs: c.userOrgs})
	f.SetOAuthUser(c.user)
	byOwner := map[string][]*fake.Repo{}
	var owners []string
	for _, fx := range fixtures.Repos() {
		r := f.AddRepo(fx.Owner, fx.Name)
		if _, err := f.SetFS(r, r.DefaultBranch, "Initial commit", fx.Files); err != nil {
			f.Close()
			return nil, fmt.Errorf("loading %s/%s: %w", fx.Owner, fx.Name, err)
		}
		f.SetPermission(r, c.user, fake.PermAdmin)
		if byOwner[fx.Owner] == nil {
			owners = append(owners, fx.Owner)
		}
		byOwner[fx.Owner] = append(byOwner[fx.Owner], r)
	}
	for _, o := range owners {
		f.AddInstallation(o, byOwner[o]...)
	}
	return f, nil
}

func main() {
	if err := run(); err != nil {
		slog.Error("fake-github stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	c, err := configFromEnv(os.Getenv)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", c.addr)
	if err != nil {
		return err
	}
	f, err := start(c, ln)
	if err != nil {
		return err
	}
	defer f.Close()
	st := f.State()
	slog.Info("fake-github listening", "addr", c.addr, "app_id", st.AppID, "repos", len(st.Repos),
		"webhook_url", c.webhookURL, "user", c.user)
	<-ctx.Done()
	return nil
}
