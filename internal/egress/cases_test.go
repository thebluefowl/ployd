// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package egress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"sync"
	"testing"
)

// tableCase is one entry of testdata/cases.json, which the edge's proxy
// tests (internal/edgeproxy) run too.
type tableCase struct {
	Name   string              `json:"name"`
	Kind   string              `json:"kind"`
	Host   string              `json:"host"`
	URL    string              `json:"url"`
	URLs   []string            `json:"urls"`
	DNS    map[string][]string `json:"dns"`
	DNSSeq [][]string          `json:"dns_seq"`
	Policy struct {
		ClusterCIDRs []string `json:"cluster_cidrs"`
		DenyCIDRs    []string `json:"deny_cidrs"`
		AllowHosts   []string `json:"allow_hosts"`
	} `json:"policy"`
	MaxRedirects int    `json:"max_redirects"`
	Expect       string `json:"expect"`
	Reason       string `json:"reason"`
	Dial         string `json:"dial"`
}

func loadCases(t *testing.T) []tableCase {
	t.Helper()
	raw, err := os.ReadFile("testdata/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Cases []tableCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	return f.Cases
}

// fakeResolver answers from a map, or from a sequence (one answer a query).
type fakeResolver struct {
	mu      sync.Mutex
	byName  map[string][]string
	seq     [][]string
	queries int
}

func (r *fakeResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queries++
	var answer []string
	if r.seq != nil {
		if r.queries > len(r.seq) {
			return nil, fmt.Errorf("no more answers for %s", host)
		}
		answer = r.seq[r.queries-1]
	} else {
		a, ok := r.byName[host]
		if !ok {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
		answer = a
	}
	out := make([]netip.Addr, 0, len(answer))
	for _, s := range answer {
		out = append(out, netip.MustParseAddr(s))
	}
	return out, nil
}

func prefixes(t *testing.T, ss []string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(ss))
	for _, s := range ss {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

func TestSharedCases(t *testing.T) {
	cases := loadCases(t)
	if len(cases) < 50 {
		t.Fatalf("only %d cases loaded", len(cases))
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			res := &fakeResolver{byName: c.DNS, seq: c.DNSSeq}
			g := &Guard{
				Policy: Policy{
					ClusterCIDRs: prefixes(t, c.Policy.ClusterCIDRs),
					DenyCIDRs:    prefixes(t, c.Policy.DenyCIDRs),
					AllowHosts:   c.Policy.AllowHosts,
				},
				Resolver: res,
			}
			ctx := context.Background()
			var err error
			var dialed []string
			switch c.Kind {
			case "host":
				_, err = g.Resolve(ctx, c.Host)
			case "url":
				var u *url.URL
				if u, err = url.Parse(c.URL); err == nil {
					err = g.CheckURL(ctx, u)
				}
			case "rebind":
				g.Dial = func(_ context.Context, _, address string) (net.Conn, error) {
					dialed = append(dialed, address)
					a, b := net.Pipe()
					_ = b.Close()
					return a, nil
				}
				var conn net.Conn
				conn, err = g.DialContext(ctx, "tcp", net.JoinHostPort(c.Host, "80"))
				if conn != nil {
					_ = conn.Close()
				}
				if res.queries != 1 {
					t.Errorf("resolver asked %d times, want exactly once", res.queries)
				}
			case "redirect":
				for i, raw := range c.URLs {
					u, perr := url.Parse(raw)
					if perr != nil {
						t.Fatal(perr)
					}
					if i == 0 {
						err = g.CheckURL(ctx, u)
					} else {
						err = g.checkHop(ctx, i, c.MaxRedirects, u)
					}
					if err != nil {
						break
					}
				}
			default:
				t.Fatalf("unknown kind %q", c.Kind)
			}
			var denied *DeniedError
			switch c.Expect {
			case "allow":
				if err != nil {
					t.Fatalf("want allow, got %v", err)
				}
			case "deny":
				if !errors.As(err, &denied) {
					t.Fatalf("want deny (%s), got %v", c.Reason, err)
				}
				if string(denied.Reason) != c.Reason {
					t.Fatalf("reason = %s, want %s (%v)", denied.Reason, c.Reason, err)
				}
			default:
				t.Fatalf("bad expect %q", c.Expect)
			}
			if c.Dial != "" {
				want := net.JoinHostPort(c.Dial, "80")
				if len(dialed) != 1 || dialed[0] != want {
					t.Fatalf("dialed %v, want only %s", dialed, want)
				}
			}
		})
	}
}

func TestCasesCoverEveryReason(t *testing.T) {
	seen := map[string]bool{}
	for _, c := range loadCases(t) {
		seen[c.Reason] = true
	}
	for _, r := range []Reason{ReasonMetadata, ReasonCluster, ReasonDenied, ReasonUnspecified, ReasonLoopback,
		ReasonPrivate, ReasonCGNAT, ReasonLinkLocal, ReasonUniqueLocal, ReasonMulticast, ReasonBroadcast,
		ReasonDocumentation, ReasonBenchmarking, ReasonReserved, ReasonInvalidHost, ReasonScheme,
		ReasonRedirectLimit, ReasonNoAddresses} {
		if !seen[string(r)] {
			t.Errorf("no case in testdata/cases.json for reason %s", r)
		}
	}
}
