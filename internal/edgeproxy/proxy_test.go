// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/thebluefowl/ployd/internal/egress"
)

// seenReq is what reached the upstream.
type seenReq struct{ pathQuery, cookie, country, host string }

type upstreamLog struct {
	mu   sync.Mutex
	seen []seenReq
}

func (u *upstreamLog) all() []seenReq {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]seenReq(nil), u.seen...)
}

// startUpstream is a loopback server recording what reaches it.
func startUpstream(t *testing.T) (netip.AddrPort, *upstreamLog) {
	t.Helper()
	l := &upstreamLog{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l.mu.Lock()
		l.seen = append(l.seen, seenReq{r.URL.RequestURI(), r.Header.Get("Cookie"), r.Header.Get(CountryHeader), r.Host})
		l.mu.Unlock()
		_, _ = fmt.Fprintf(w, "upstream saw %s", r.URL.RequestURI())
	}))
	t.Cleanup(srv.Close)
	return netip.MustParseAddrPort(srv.Listener.Addr().String()), l
}

// fakeDNS answers from a map; unlisted names do not resolve.
type fakeDNS map[string][]netip.Addr

func (d fakeDNS) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if a, ok := d[host]; ok {
		return a, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

// proxyEdge is an edge for host p.test whose manifest has the given routes.
func proxyEdge(t *testing.T, g *egress.Guard, geo *Geo, routes []map[string]string) *Edge {
	t.Helper()
	s := newStore()
	key := s.release(rel("proxy"), files{"/index.html": "<html><head></head></html>"}, nil, map[string]any{"routes": routes})
	return newEdgeWith(t, Config{Store: s, MemoryBytes: 1 << 20, Guard: g, Geo: geo},
		snapshot(1, spaRoute("p.test", "e", key)))
}

func TestProxyRewritesAndPloydPathsAreNeverForwarded(t *testing.T) {
	addr, log := startUpstream(t)
	// The upstream is loopback; only the allowlist lets the test reach it,
	// the same exception a same-team Service gets.
	g := egress.New(egress.Policy{AllowHosts: []string{"upstream.test"}})
	g.Resolver = fakeDNS{"upstream.test": {addr.Addr()}}
	e := proxyEdge(t, g, nil, []map[string]string{
		{"source": "/api/*", "destination": fmt.Sprintf("http://upstream.test:%d/v1/:splat", addr.Port())},
		{"source": "/*", "destination": fmt.Sprintf("http://upstream.test:%d/all/:splat", addr.Port())},
	})
	r := do(e, "POST", "p.test", "/api/users/7?x=1", "Cookie", "a=1; __ployd_access=secret; b=2")
	mustEq(t, "status", r.status, 200)
	mustEq(t, "body", r.body, "upstream saw /v1/users/7?x=1")
	seen := log.all()
	if len(seen) != 1 || seen[0].cookie != "a=1; b=2" {
		t.Fatalf("the access cookie must not leave the edge: %+v", seen)
	}
	// A catch-all rewrite still never sees /__ployd/*.
	for _, p := range []string{"/__ployd/env.js", "/__ployd/anything", "/__ployd/auth", "/__ployd"} {
		if s := get(e, "p.test", p).status; s != 404 && s != 403 {
			t.Errorf("%s: %d", p, s)
		}
	}
	mustEq(t, "forwarded", len(log.all()), 1)
	mustEq(t, "catch-all", get(e, "p.test", "/other").body, "upstream saw /all/other")
	if m := metricsText(t, e); !strings.Contains(m, "ployd_edge_proxied_total 2\n") {
		t.Errorf("metrics: %s", m)
	}
}

// Every address the shared outbound-guard table refuses is refused as a
// proxy rewrite target too, before any connection is made.
func TestRewriteToARefusedAddressIsRefused(t *testing.T) {
	raw, err := os.ReadFile("../egress/testdata/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var table struct {
		Cases []struct {
			Name, Kind, Host, Expect string
			DNS                      map[string][]string
			Policy                   struct {
				ClusterCIDRs []string `json:"cluster_cidrs"`
				DenyCIDRs    []string `json:"deny_cidrs"`
				AllowHosts   []string `json:"allow_hosts"`
			}
		}
	}
	if err := json.Unmarshal(raw, &table); err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, c := range table.Cases {
		if c.Kind != "host" || c.Expect != "deny" {
			continue
		}
		dns := fakeDNS{}
		for name, ips := range c.DNS {
			dns[name] = []netip.Addr{}
			for _, ip := range ips {
				dns[name] = append(dns[name], netip.MustParseAddr(ip))
			}
		}
		pfx := func(ss []string) (out []netip.Prefix) {
			for _, s := range ss {
				out = append(out, netip.MustParsePrefix(s))
			}
			return
		}
		g := egress.New(egress.Policy{ClusterCIDRs: pfx(c.Policy.ClusterCIDRs), DenyCIDRs: pfx(c.Policy.DenyCIDRs), AllowHosts: c.Policy.AllowHosts})
		g.Resolver = dns
		g.Dial = func(context.Context, string, string) (net.Conn, error) {
			t.Errorf("%s: a connection was attempted", c.Name)
			return nil, io.EOF
		}
		host := c.Host
		if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
			host = "[" + host + "]"
		}
		e := proxyEdge(t, g, nil, []map[string]string{{"source": "/p/*", "destination": "http://" + host + "/:splat"}})
		start := time.Now()
		r := get(e, "p.test", "/p/x")
		checked++
		if r.status != 502 || r.h("X-Ployd-Error") != "egress-refused" {
			t.Errorf("%s: %d %q %s", c.Name, r.status, r.h("X-Ployd-Error"), r.body)
		}
		if time.Since(start) > 5*time.Second {
			t.Errorf("%s: the refusal waited on a connection", c.Name)
		}
	}
	if checked < 50 {
		t.Fatalf("only %d cases", checked)
	}
}

func TestProxiedRequestsCarryTheClientCountry(t *testing.T) {
	addr, log := startUpstream(t)
	newGuard := func() *egress.Guard {
		g := egress.New(egress.Policy{AllowHosts: []string{"upstream.test"}})
		g.Resolver = fakeDNS{"upstream.test": {addr.Addr()}}
		return g
	}
	routes := []map[string]string{{"source": "/*", "destination": fmt.Sprintf("http://upstream.test:%d/:splat", addr.Port())}}
	geo, err := GeoFromBytes(countryDB("SG"))
	if err != nil {
		t.Fatal(err)
	}
	e := proxyEdge(t, newGuard(), geo, routes)
	do(e, "GET", "p.test", "/a", "X-Forwarded-For", "1.2.3.4", CountryHeader, "US")
	do(e, "GET", "p.test", "/b", "X-Forwarded-For", "9.9.9.9", CountryHeader, "US")
	seen := log.all()
	mustEq(t, "requests", len(seen), 2)
	mustEq(t, "looked up", seen[0].country, "SG")
	mustEq(t, "unknown address, forged header dropped", seen[1].country, "")
	// Without a database the header is never sent, forged or not.
	e = proxyEdge(t, newGuard(), nil, routes)
	do(e, "GET", "p.test", "/c", "X-Forwarded-For", "1.2.3.4", CountryHeader, "US")
	mustEq(t, "no database", log.all()[2].country, "")
}

func TestOnlyPublicRedirectsAreNotFollowed(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/", http.StatusFound)
	}))
	t.Cleanup(up.Close)
	u, _ := url.Parse(up.URL)
	g := egress.New(egress.Policy{AllowHosts: []string{"upstream.test"}})
	g.Resolver = fakeDNS{"upstream.test": {netip.MustParseAddr("127.0.0.1")}}
	e := proxyEdge(t, g, nil, []map[string]string{{"source": "/*", "destination": "http://upstream.test:" + u.Port() + "/:splat"}})
	r := get(e, "p.test", "/x")
	mustEq(t, "status", r.status, 302)
	mustEq(t, "location", r.h("Location"), "http://169.254.169.254/")
}

func TestNoGuardRefusesRewrites(t *testing.T) {
	e := proxyEdge(t, nil, nil, []map[string]string{{"source": "/*", "destination": "http://example.com/:splat"}})
	mustEq(t, "status", get(e, "p.test", "/x").status, 502)
}

// --- over real sockets ---

func fetch(t *testing.T, addr, host, path string) (int, string) {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), "GET", "http://"+addr+path, nil)
	req.Host = host
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

func TestListeners(t *testing.T) {
	s := newStore()
	key := s.release(rel("tcp"), files{"/index.html": "<html><head></head>over tcp</html>"}, nil, nil)
	// Storage that cannot be reached: not ready until a map is installed.
	dead := &memStore{fail: io.ErrUnexpectedEOF, objs: map[string][]byte{}, mod: map[string]time.Time{}, gets: map[string]int{}}
	cold, err := New(t.Context(), Config{Store: dead, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cold.Close)
	admin := httptest.NewServer(cold.AdminHandler())
	t.Cleanup(admin.Close)
	a := strings.TrimPrefix(admin.URL, "http://")
	mustEq(t, "healthz", func() int { c, _ := fetch(t, a, "x", "/healthz"); return c }(), 200)
	c, body := fetch(t, a, "x", "/readyz")
	mustEq(t, "readyz cold", c, 503)
	mustEq(t, "readyz body", body, "no route map loaded yet\n")
	cold.Routes.Install(TableFromSnapshot(snapshot(0)))
	c, _ = fetch(t, a, "x", "/readyz")
	mustEq(t, "readyz loaded", c, 200)

	e := newEdge(t, s, spaRoute("tcp.test", "e", key))
	ln := listen(t)
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- e.Serve(ctx, ln) }()
	c, body = fetch(t, ln.Addr().String(), "tcp.test", "/x/y")
	mustEq(t, "status", c, 200)
	if !strings.Contains(body, "over tcp") {
		t.Errorf("body %q", body)
	}
	admin2 := httptest.NewServer(e.AdminHandler())
	t.Cleanup(admin2.Close)
	c, m := fetch(t, strings.TrimPrefix(admin2.URL, "http://"), "x", "/metrics")
	mustEq(t, "metrics", c, 200)
	for _, want := range []string{
		`ployd_edge_responses_total{code="2xx"} 1`, "ployd_edge_route_revision 1", `ployd_edge_blob_reads_total{source="store"} 1`,
	} {
		if !strings.Contains(m, want) {
			t.Errorf("metrics lack %q:\n%s", want, m)
		}
	}
	stop()
	if err := <-done; err != nil {
		t.Errorf("serve: %v", err)
	}
}

// The edge answers cleartext HTTP/2 (prior knowledge) as well as HTTP/1.1.
func TestServesCleartextHTTP2(t *testing.T) {
	s := newStore()
	key := s.release(rel("h2"), files{"/index.html": "<html><head></head>h2</html>"}, nil, nil)
	e := newEdge(t, s, spaRoute("h2.test", "e", key))
	ln := listen(t)
	srv := NewHTTPServer(e)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	client := &http.Client{Transport: &http.Transport{Protocols: &p}}
	req, _ := http.NewRequestWithContext(t.Context(), "GET", "http://"+ln.Addr().String()+"/", nil)
	req.Host = "h2.test"
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	mustEq(t, "proto", res.ProtoMajor, 2)
	mustEq(t, "status", res.StatusCode, 200)
}
