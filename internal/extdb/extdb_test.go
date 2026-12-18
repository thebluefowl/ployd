// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package extdb_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"errors"
	"io"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/thebluefowl/ployd/internal/egress"
	"github.com/thebluefowl/ployd/internal/extdb"
)

func TestValidate(t *testing.T) {
	ok := []struct{ engine, url, token, tls string }{
		{"postgres", "postgres://u:p@db.example.com:5432/app?sslmode=require", "", "require"},
		{"postgres", "postgresql://db.example.com/app", "", "verify-full"},
		{"mysql", "mysql://u:p@db.example.com/app", "", "require"},
		{"mongodb", "mongodb+srv://u:p@cluster0.example.net/app", "", "require"},
		{"mongodb", "mongodb://u:p@a.example.net:27017,b.example.net:27018/app", "", "disable"},
		{"redis", "rediss://default:p@cache.example.com:6380", "", "require"},
		{"redis", "redis://cache.example.com", "", "disable"},
		{"redis_rest", "https://eu1-x.example.io", "tok", "require"},
		{"url", "amqp://u:p@mq.example.com:5672/vh", "", "disable"},
	}
	for _, c := range ok {
		if err := extdb.Validate(c.engine, c.url, c.token, c.tls); err != nil {
			t.Errorf("%s %s: %v", c.engine, c.url, err)
		}
	}
	bad := []struct{ engine, url, token, tls string }{
		{"oracle", "oracle://x", "", "require"},
		{"postgres", "mysql://u:p@db/app", "", "require"},
		{"postgres", "postgres://u:p@db/app", "", "maybe"},
		{"postgres", "postgres:///app", "", "require"},
		{"postgres", "postgres://u:p@db:99999/app", "", "require"},
		{"redis", "redis://cache.example.com", "", "require"},
		{"redis_rest", "https://eu1.example.io", "", "require"},
		{"redis_rest", "https://u:p@eu1.example.io", "Tk9zz", "require"},
		{"redis_rest", "https://eu1.example.io", "Tk9zz", "disable"},
		{"postgres", "postgres://db/app", "Tk9zz", "require"},
		{"url", "amqp://mq.example.com/vh", "", "disable"}, // no port, no default
		{"postgres", "postgres://u:p@db/a b", "", "require"},
	}
	for _, c := range bad {
		err := extdb.Validate(c.engine, c.url, c.token, c.tls)
		if !errors.Is(err, extdb.ErrInvalid) {
			t.Errorf("%s %s accepted (%v)", c.engine, c.url, err)
			continue
		}
		if strings.Contains(err.Error(), ":p@") || strings.Contains(err.Error(), "Tk9zz") {
			t.Errorf("error quotes the secret: %v", err)
		}
	}
	// url.Parse's own error quotes the URL; Validate never does.
	if err := extdb.Validate("postgres", "postgres://u:S3cret%zz@db/app", "", "require"); err == nil ||
		strings.Contains(err.Error(), "S3cret") {
		t.Errorf("bad escape: %v", err)
	}
}

func TestDescribeNeverShowsSecrets(t *testing.T) {
	d := extdb.Describe("postgres://app:S3cretPw@db.example.com:5432/main?password=S3cretQ&sslmode=require#frag")
	if d.Host != "db.example.com:5432" || d.Database != "main" || d.Username != "app" {
		t.Fatalf("%+v", d)
	}
	if d.RedactedURL != "postgres://app@db.example.com:5432/main" {
		t.Fatalf("redacted %q", d.RedactedURL)
	}
	for _, v := range []string{d.Host, d.Database, d.Username, d.RedactedURL} {
		if strings.Contains(v, "S3cret") {
			t.Fatalf("secret in %q", v)
		}
	}
}

func TestValuesAndNames(t *testing.T) {
	if got := extdb.Values("postgres", "require", "DATABASE_URL", "postgres://u:p@db/app", ""); got["DATABASE_URL"] != "postgres://u:p@db/app?sslmode=require" {
		t.Fatalf("%v", got)
	}
	if got := extdb.Values("postgres", "verify-full", "DB", "postgres://db/app?application_name=x", ""); got["DB"] != "postgres://db/app?application_name=x&sslmode=verify-full" {
		t.Fatalf("%v", got)
	}
	if got := extdb.Values("postgres", "disable", "DB", "postgres://db/app?sslmode=prefer", ""); got["DB"] != "postgres://db/app?sslmode=prefer" {
		t.Fatalf("the URL's own sslmode wins: %v", got)
	}
	if got := extdb.Values("mysql", "require", "DATABASE_URL", "mysql://u:p@db/app", ""); got["DATABASE_URL"] != "mysql://u:p@db/app" {
		t.Fatalf("%v", got)
	}
	got := extdb.Values("redis_rest", "require", "UPSTASH_REDIS_REST_URL", "https://x.example.io", "tok")
	if len(got) != 2 || got["UPSTASH_REDIS_REST_URL"] != "https://x.example.io" || got["UPSTASH_REDIS_REST_TOKEN"] != "tok" {
		t.Fatalf("%v", got)
	}
	if extdb.TokenEnvVar("KV") != "KV_TOKEN" || extdb.DefaultEnvVar("mongodb") != "MONGODB_URI" ||
		extdb.DefaultEnvVar("url") != "DATABASE_URL" {
		t.Fatal("names")
	}
	if extdb.ValidEnvVarName("PLOYD_DB") || !extdb.ValidEnvVarName("DATABASE_URL") || extdb.ValidEnvVarName("1X") {
		t.Fatal("env var names")
	}
}

func TestSpecForCarriesNoCredentials(t *testing.T) {
	s, err := extdb.SpecFor("postgres", "postgres://app:S3cret@db.example.com/app?password=S3cret", "require")
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Targets) != 1 || s.Targets[0] != "db.example.com:5432" || s.DirectTLS {
		t.Fatalf("%+v", s)
	}
	s, _ = extdb.SpecFor("mongodb", "mongodb+srv://u:p@cluster0.example.net/app", "require")
	if s.SRV != "cluster0.example.net" || !s.DirectTLS {
		t.Fatalf("%+v", s)
	}
	s, _ = extdb.SpecFor("redis_rest", "https://x.example.io", "require")
	if s.Targets[0] != "x.example.io:443" || !s.DirectTLS {
		t.Fatalf("%+v", s)
	}
}

// --- the probe, against local fake servers -------------------------------

func loopbackProber() *extdb.Prober {
	return &extdb.Prober{Guard: egress.New(egress.Policy{AllowHosts: []string{"127.0.0.1"}}), Timeout: 3 * time.Second}
}

func serve(t *testing.T, handle func(net.Conn)) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				handle(c)
			}()
		}
	}()
	return l.Addr().String()
}

func selfSigned(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "db.test"},
		DNSNames: []string{"db.test"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func tlsServe(cert tls.Certificate) func(net.Conn) {
	return func(c net.Conn) {
		tc := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
		_ = tc.Handshake()
	}
}

func fakePostgres(answer byte, cert tls.Certificate) func(net.Conn) {
	return func(c net.Conn) {
		req := make([]byte, 8)
		if _, err := io.ReadFull(c, req); err != nil || binary.BigEndian.Uint32(req[4:]) != 80877103 {
			return
		}
		_, _ = c.Write([]byte{answer})
		if answer == 'S' {
			tlsServe(cert)(c)
		}
	}
}

func fakeMySQL(ssl bool, cert tls.Certificate) func(net.Conn) {
	return func(c net.Conn) {
		body := []byte{10}
		body = append(body, "8.0.40"...)
		body = append(body, 0, 1, 0, 0, 0)
		body = append(body, make([]byte, 8)...)
		body = append(body, 0)
		caps := uint16(0x0200)
		if ssl {
			caps |= 0x0800
		}
		body = binary.LittleEndian.AppendUint16(body, caps)
		body = append(body, 33, 2, 0)
		pkt := append([]byte{byte(len(body)), 0, 0, 0}, body...)
		_, _ = c.Write(pkt)
		if !ssl {
			return
		}
		req := make([]byte, 36)
		if _, err := io.ReadFull(c, req); err != nil || binary.LittleEndian.Uint32(req[4:8])&0x0800 == 0 {
			return
		}
		tlsServe(cert)(c)
	}
}

func TestProbe(t *testing.T) {
	ctx := context.Background()
	cert := selfSigned(t)
	p := loopbackProber()
	cases := []struct {
		name string
		spec extdb.Spec
		ok   bool
		note string
	}{
		{"tcp only", extdb.Spec{Engine: "url", TLS: "disable", Targets: []string{serve(t, func(net.Conn) {})}}, true, "reachable"},
		{"postgres TLS offered", extdb.Spec{Engine: "postgres", TLS: "require", Targets: []string{serve(t, fakePostgres('S', cert))}}, true, "TLS offered"},
		{"postgres TLS refused", extdb.Spec{Engine: "postgres", TLS: "require", Targets: []string{serve(t, fakePostgres('N', cert))}}, false, "does not offer TLS"},
		{"postgres self-signed with verify-full", extdb.Spec{Engine: "postgres", TLS: "verify-full", Targets: []string{serve(t, fakePostgres('S', cert))}}, false, "certificate not valid"},
		{"mysql TLS", extdb.Spec{Engine: "mysql", TLS: "require", Targets: []string{serve(t, fakeMySQL(true, cert))}}, true, "TLS offered"},
		{"mysql without TLS", extdb.Spec{Engine: "mysql", TLS: "require", Targets: []string{serve(t, fakeMySQL(false, cert))}}, false, "does not offer TLS"},
		{"mysql plaintext allowed", extdb.Spec{Engine: "mysql", TLS: "disable", Targets: []string{serve(t, fakeMySQL(false, cert))}}, true, "reachable"},
		{"rediss", extdb.Spec{Engine: "redis", TLS: "require", DirectTLS: true, Targets: []string{serve(t, tlsServe(cert))}}, true, "TLS"},
		{"nothing listening", extdb.Spec{Engine: "redis", TLS: "disable", Targets: []string{closedPort(t)}}, false, "connection refused"},
	}
	for _, c := range cases {
		r := p.Probe(ctx, c.spec)
		if r.OK != c.ok || !strings.Contains(r.Message, c.note) {
			t.Errorf("%s: %+v, want ok=%v and %q", c.name, r, c.ok, c.note)
		}
	}
	// One of several hosts answering is enough.
	r := p.Probe(ctx, extdb.Spec{Engine: "mongodb", TLS: "disable", Targets: []string{closedPort(t), serve(t, func(net.Conn) {})}})
	if !r.OK {
		t.Errorf("replica set: %+v", r)
	}
}

func closedPort(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a := l.Addr().String()
	_ = l.Close()
	return a
}

// The test goes through internal/egress: private, loopback and metadata
// addresses are refused unless an admin allowed them.
func TestProbeGoesThroughEgressRules(t *testing.T) {
	p := &extdb.Prober{Guard: egress.New(egress.Policy{})}
	for _, target := range []string{serve(t, func(net.Conn) {}), "10.1.2.3:5432", "169.254.169.254:80"} {
		r := p.Probe(context.Background(), extdb.Spec{Engine: "postgres", TLS: "disable", Targets: []string{target}})
		if r.OK || !strings.Contains(r.Message, "outbound rules") {
			t.Errorf("%s: %+v", target, r)
		}
	}
	srv := &extdb.Prober{Guard: egress.New(egress.Policy{}), LookupSRV: func(context.Context, string, string, string) (string, []*net.SRV, error) {
		return "", []*net.SRV{{Target: "127.0.0.1.", Port: 27017}}, nil
	}}
	if r := srv.Probe(context.Background(), extdb.Spec{Engine: "mongodb", TLS: "require", SRV: "cluster0.example.net", DirectTLS: true}); r.OK ||
		!strings.Contains(r.Message, "outbound rules") {
		t.Errorf("SRV target: %+v", r)
	}
}

func TestRunCheckWritesTheResult(t *testing.T) {
	spec := `{"engine":"postgres","targets":["10.0.0.5:5432"],"tls":"disable"}`
	var out, stdout strings.Builder
	code := extdb.RunCheck(context.Background(), func(k string) string {
		if k == extdb.EnvSpec {
			return spec
		}
		return ""
	}, &out, &stdout, time.Second)
	if code != 0 || !strings.Contains(out.String(), `"ok":false`) || !strings.Contains(out.String(), "outbound rules") {
		t.Fatalf("%d %s", code, out.String())
	}
	out.Reset()
	extdb.RunCheck(context.Background(), func(string) string { return "" }, &out, &stdout, time.Second)
	if !strings.Contains(out.String(), "no valid spec") {
		t.Fatal(out.String())
	}
}
