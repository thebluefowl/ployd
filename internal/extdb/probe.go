// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package extdb

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/thebluefowl/ployd/internal/egress"
)

// Spec is what the reachability test needs: addresses and the TLS demand,
// never credentials. ployd-operator derives it from the connection's URL
// and passes it to the test pod.
type Spec struct {
	Engine string `json:"engine"`
	// Targets are host:port pairs; any one answering is enough (a
	// replica set or a list of hosts).
	Targets []string `json:"targets,omitempty"`
	// SRV is the host of a mongodb+srv URL, looked up as
	// _mongodb._tcp.<SRV> by the test.
	SRV string `json:"srv,omitempty"`
	// TLS is the connection's tlsMode.
	TLS string `json:"tls"`
	// DirectTLS: TLS starts with the first byte (rediss, https, mongodb
	// with TLS, a generic URL with TLS); otherwise postgres and mysql
	// upgrade in their own protocol and the rest are plain TCP.
	DirectTLS bool `json:"directTls,omitempty"`
}

// SpecFor derives the test of a connection.
func SpecFor(engine, rawURL, tlsMode string) (Spec, error) {
	if err := Validate(engine, rawURL, tokenPlaceholder(engine), tlsMode); err != nil {
		return Spec{}, err
	}
	u, _ := parse(rawURL)
	s := Spec{Engine: engine, TLS: tlsMode}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "mongodb+srv" {
		s.SRV = u.Hostname()
	} else {
		s.Targets, _ = Hosts(engine, rawURL)
	}
	switch engine {
	case Postgres, MySQL:
	case Redis:
		s.DirectTLS = scheme == "rediss"
	case RedisREST:
		s.DirectTLS = true
	default:
		s.DirectTLS = tlsMode != TLSDisable
	}
	return s, nil
}

// tokenPlaceholder lets SpecFor reuse Validate, which wants a token for
// redis_rest (the test never sees it).
func tokenPlaceholder(engine string) string {
	if engine == RedisREST {
		return "x"
	}
	return ""
}

// Result is what a test found. Message names addresses only.
type Result struct {
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}

// MaxMessage bounds Result.Message (a pod's termination message holds
// 4 KiB).
const MaxMessage = 1024

// Prober runs tests through the outbound guard.
type Prober struct {
	Guard *egress.Guard
	// Timeout per address (default 10 s).
	Timeout time.Duration
	// LookupSRV defaults to net.DefaultResolver's.
	LookupSRV func(ctx context.Context, service, proto, name string) (string, []*net.SRV, error)
}

// Probe tests s: every target is tried and the test passes when one
// answers as s demands.
func (p *Prober) Probe(ctx context.Context, s Spec) Result {
	targets := s.Targets
	if s.SRV != "" {
		lookup := p.LookupSRV
		if lookup == nil {
			lookup = net.DefaultResolver.LookupSRV
		}
		_, srvs, err := lookup(ctx, "mongodb", "tcp", s.SRV)
		if err != nil || len(srvs) == 0 {
			return Result{Message: "no SRV record _mongodb._tcp." + s.SRV}
		}
		for _, r := range srvs[:min(len(srvs), 16)] {
			targets = append(targets, net.JoinHostPort(strings.TrimSuffix(r.Target, "."), strconv.Itoa(int(r.Port))))
		}
	}
	if len(targets) == 0 {
		return Result{Message: "nothing to test"}
	}
	var notes []string
	ok := false
	for _, t := range targets {
		err := p.one(ctx, s, t)
		if err == nil {
			ok = true
			notes = append(notes, t+" reachable"+tlsNote(s))
			continue
		}
		notes = append(notes, t+": "+err.Error())
	}
	msg := strings.Join(notes, "; ")
	if len(msg) > MaxMessage {
		msg = msg[:MaxMessage-3] + "..."
	}
	return Result{OK: ok, Message: msg}
}

func tlsNote(s Spec) string {
	switch {
	case s.TLS == TLSVerifyFull:
		return ", TLS certificate verified"
	case s.TLS == TLSRequire:
		return ", TLS offered"
	case s.DirectTLS:
		return ", TLS"
	}
	return ""
}

func (p *Prober) one(ctx context.Context, s Spec, target string) error {
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := p.Guard.DialContext(ctx, "tcp", target)
	if err != nil {
		return describeDialErr(err)
	}
	defer func() { _ = conn.Close() }()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	host, _, _ := net.SplitHostPort(target)
	switch {
	case s.DirectTLS:
		return handshake(ctx, conn, host, s.TLS)
	case s.Engine == Postgres && s.TLS != TLSDisable:
		return postgresTLS(ctx, conn, host, s.TLS)
	case s.Engine == MySQL:
		return mysql(ctx, conn, host, s.TLS)
	}
	return nil
}

// describeDialErr keeps the guard's refusal and a short reason, without
// the resolver's chatter.
func describeDialErr(err error) error {
	var d *egress.DeniedError
	if errors.As(err, &d) {
		return fmt.Errorf("refused by Ployd's outbound rules (%s)", d.Reason)
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return errors.New("no answer (timed out)")
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "connection refused"):
		return errors.New("connection refused")
	case strings.Contains(msg, "no such host"):
		return errors.New("the host name does not resolve")
	}
	return errors.New("cannot connect")
}

func handshake(ctx context.Context, conn net.Conn, host, mode string) error {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host}
	if mode != TLSVerifyFull {
		// require: TLS must be offered; the certificate is not checked.
		cfg.InsecureSkipVerify = true //nolint:gosec // tlsMode require does not verify, by definition
	}
	tc := tls.Client(conn, cfg)
	if err := tc.HandshakeContext(ctx); err != nil {
		var cv *tls.CertificateVerificationError
		if errors.As(err, &cv) {
			return errors.New("TLS certificate not valid for " + host)
		}
		return errors.New("TLS handshake failed")
	}
	return nil
}

// postgresTLS sends SSLRequest; the server answers S (then TLS) or N.
func postgresTLS(ctx context.Context, conn net.Conn, host, mode string) error {
	req := make([]byte, 8)
	binary.BigEndian.PutUint32(req[0:4], 8)
	binary.BigEndian.PutUint32(req[4:8], 80877103)
	if _, err := conn.Write(req); err != nil {
		return errors.New("connection closed")
	}
	var b [1]byte
	if _, err := io.ReadFull(conn, b[:]); err != nil {
		return errors.New("no answer to the Postgres TLS request")
	}
	switch b[0] {
	case 'S':
		return handshake(ctx, conn, host, mode)
	case 'N':
		return errors.New("the server does not offer TLS (set tlsMode to disable to accept that)")
	}
	return errors.New("the server does not speak the Postgres protocol")
}

// MySQL capability flags.
const (
	mysqlClientSSL        = 0x00000800
	mysqlClientProtocol41 = 0x00000200
	mysqlSecureConnection = 0x00008000
)

// mysql reads the server greeting and, when TLS is demanded, checks the
// server offers it and upgrades (SSLRequest packet, then TLS).
func mysql(ctx context.Context, conn net.Conn, host, mode string) error {
	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return errors.New("no MySQL greeting")
	}
	n := int(hdr[0]) | int(hdr[1])<<8 | int(hdr[2])<<16
	if n < 1 || n > 1<<16 {
		return errors.New("the server does not speak the MySQL protocol")
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(conn, body); err != nil {
		return errors.New("truncated MySQL greeting")
	}
	if body[0] == 0xff {
		return errors.New("the server refused the connection (MySQL error packet)")
	}
	if body[0] != 10 {
		return errors.New("the server does not speak the MySQL protocol")
	}
	// protocol(1) version(NUL-terminated) thread id(4) auth data(8)
	// filler(1) capability flags lower(2).
	i := 1
	for i < len(body) && body[i] != 0 {
		i++
	}
	i += 1 + 4 + 8 + 1
	if i+2 > len(body) {
		return errors.New("truncated MySQL greeting")
	}
	caps := uint32(binary.LittleEndian.Uint16(body[i : i+2]))
	if mode == TLSDisable {
		return nil
	}
	if caps&mysqlClientSSL == 0 {
		return errors.New("the server does not offer TLS (set tlsMode to disable to accept that)")
	}
	pkt := make([]byte, 4+32)
	pkt[0], pkt[3] = 32, hdr[3]+1
	binary.LittleEndian.PutUint32(pkt[4:8], mysqlClientSSL|mysqlClientProtocol41|mysqlSecureConnection)
	binary.LittleEndian.PutUint32(pkt[8:12], 1<<24)
	pkt[12] = 33 // utf8_general_ci
	if _, err := conn.Write(pkt); err != nil {
		return errors.New("connection closed")
	}
	return handshake(ctx, conn, host, mode)
}
