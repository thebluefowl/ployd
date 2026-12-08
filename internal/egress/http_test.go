// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package egress

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// httptest listens on 127.0.0.1, so these tests allowlist that literal and
// nothing else.
func testGuard(dns map[string][]string) (*Guard, *[]string) {
	var mu sync.Mutex
	var dialed []string
	d := &net.Dialer{}
	g := &Guard{
		Policy:   Policy{AllowHosts: []string{"127.0.0.1"}},
		Resolver: &fakeResolver{byName: dns},
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			mu.Lock()
			dialed = append(dialed, address)
			mu.Unlock()
			return d.DialContext(ctx, network, address)
		},
	}
	return g, &dialed
}

func wantReason(t *testing.T, err error, r Reason) {
	t.Helper()
	var d *DeniedError
	if !errors.As(err, &d) || d.Reason != r {
		t.Fatalf("want refusal %s, got %v", r, err)
	}
}

func TestClientReachesAllowlistedServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()
	g, _ := testGuard(nil)
	resp, err := NewHTTPClient(g, ClientOptions{}).Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "ok" {
		t.Fatalf("body %q", body)
	}
}

func TestClientRefusesLoopbackWithoutAllowlist(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	g, dialed := testGuard(nil)
	g.Policy.AllowHosts = nil
	_, err := NewHTTPClient(g, ClientOptions{}).Get(srv.URL)
	wantReason(t, err, ReasonLoopback)
	if len(*dialed) != 0 {
		t.Fatalf("dialed %v", *dialed)
	}
}

func TestRedirectToMetadataIsRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/iam", http.StatusFound)
	}))
	defer srv.Close()
	g, dialed := testGuard(nil)
	_, err := NewHTTPClient(g, ClientOptions{}).Get(srv.URL)
	wantReason(t, err, ReasonMetadata)
	for _, d := range *dialed {
		if strings.HasPrefix(d, "169.254.") {
			t.Fatalf("connected to %s", d)
		}
	}
}

func TestRedirectToPrivateNameIsRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://db.internal:5432/", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	g, _ := testGuard(map[string][]string{"db.internal": {"10.0.0.7"}})
	_, err := NewHTTPClient(g, ClientOptions{}).Get(srv.URL)
	wantReason(t, err, ReasonPrivate)
}

func TestRedirectLimit(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/again", http.StatusFound)
	}))
	defer srv.Close()
	g, _ := testGuard(nil)
	_, err := NewHTTPClient(g, ClientOptions{MaxRedirects: 3}).Get(srv.URL)
	wantReason(t, err, ReasonRedirectLimit)
}

func TestProxyEnvironmentIgnored(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://192.0.2.1:3128")
	t.Setenv("HTTPS_PROXY", "http://192.0.2.1:3128")
	t.Setenv("NO_PROXY", "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "direct")
	}))
	defer srv.Close()
	g, dialed := testGuard(nil)
	resp, err := NewHTTPClient(g, ClientOptions{}).Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	u, _ := url.Parse(srv.URL)
	if len(*dialed) != 1 || (*dialed)[0] != u.Host {
		t.Fatalf("dialed %v, want only %s", *dialed, u.Host)
	}
}

// The client resolves a name once and connects to what it checked, even when
// the next DNS answer would be private.
func TestClientPinsCheckedAddress(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "pinned")
	}))
	defer srv.Close()
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	res := &fakeResolver{seq: [][]string{{"93.184.216.34"}, {"10.0.0.1"}}}
	var dialed []string
	g := &Guard{
		Resolver: res,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			dialed = append(dialed, address)
			// Stand in for the public host: route to the test server.
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		},
	}
	resp, err := NewHTTPClient(g, ClientOptions{}).Get("http://rebind.example:" + strconv.Itoa(port) + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	want := netip.AddrPortFrom(netip.MustParseAddr("93.184.216.34"), uint16(port)).String()
	if res.queries != 1 || len(dialed) != 1 || dialed[0] != want {
		t.Fatalf("queries=%d dialed=%v want %s", res.queries, dialed, want)
	}
}

func TestDialContextRefusesMappedAndAllowsService(t *testing.T) {
	g := &Guard{
		Policy: Policy{
			ClusterCIDRs: []netip.Prefix{netip.MustParsePrefix("10.96.0.0/12")},
			AllowHost:    func(h string) bool { return h == "api.ployd-t-acme.svc.cluster.local" },
		},
		Resolver: &fakeResolver{byName: map[string][]string{"api.ployd-t-acme.svc.cluster.local": {"10.96.0.20"}}},
		Dial: func(context.Context, string, string) (net.Conn, error) {
			a, b := net.Pipe()
			_ = b.Close()
			return a, nil
		},
	}
	_, err := g.DialContext(context.Background(), "tcp", "[::ffff:10.96.0.1]:443")
	wantReason(t, err, ReasonCluster)
	conn, err := g.DialContext(context.Background(), "tcp", "api.ployd-t-acme.svc.cluster.local:80")
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
}
