// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package domains_test

import (
	"context"
	"errors"
	"testing"

	"github.com/thebluefowl/ployd/internal/domains"
	fakedns "github.com/thebluefowl/ployd/internal/fakes/dns"
)

// Acceptance: names under the main or preview domain and reserved labels
// are refused.
func TestValidate(t *testing.T) {
	for host, want := range map[string]error{
		"www.acme.com":             nil,
		"acme.com":                 nil,
		"shop.eu.acme.co.uk":       nil,
		"apps.acme.test":           domains.ErrReserved, // the main domain itself
		"web.apps.acme.test":       domains.ErrReserved, // a project's hostname
		"a.b.apps.acme.test":       domains.ErrReserved,
		"api.apps.acme.test":       domains.ErrReserved, // reserved label
		"hooks.apps.acme.test":     domains.ErrReserved,
		"registry.apps.acme.test":  domains.ErrReserved,
		"admin.apps.acme.test":     domains.ErrReserved,
		"www.apps.acme.test":       domains.ErrReserved,
		"web-pr-3.acme-preview.io": domains.ErrReserved, // preview domain
		"acme-preview.io":          domains.ErrReserved,
		"localhost":                domains.ErrInvalid,
		"Upper.example.com":        domains.ErrInvalid, // callers normalise first
		"-x.example.com":           domains.ErrInvalid,
		"x_y.example.com":          domains.ErrInvalid,
		"example.123":              domains.ErrInvalid,
	} {
		err := domains.Validate(host, "apps.acme.test", "acme-preview.io")
		if !errors.Is(err, want) || (want == nil) != (err == nil) {
			t.Errorf("%s: %v, want %v", host, err, want)
		}
	}
	if got := domains.Normalize(" WWW.Acme.COM. "); got != "www.acme.com" {
		t.Errorf("normalize: %q", got)
	}
}

func TestState(t *testing.T) {
	for _, c := range []struct{ v, tls, want string }{
		{"pending_dns", "pending", "pending_dns"},
		{"pending_ownership", "pending", "pending_ownership"},
		{"verified", "pending", "pending_certificate"},
		{"verified", "issued", "active"},
		{"error", "pending", "error"},
		{"verified", "error", "error"},
	} {
		if got := domains.State(c.v, c.tls); got != c.want {
			t.Errorf("State(%s, %s) = %s, want %s", c.v, c.tls, got, c.want)
		}
	}
}

func TestTargetDefault(t *testing.T) {
	tg := domains.TargetConfig{}.For("Apps.Acme.test")
	if tg.CNAME != "cname.apps.acme.test" {
		t.Fatalf("%+v", tg)
	}
	tg = domains.TargetConfig{CNAME: "edge.acme.net.", Addresses: []string{"203.0.113.7"}}.For("apps.acme.test")
	if tg.CNAME != "edge.acme.net" || tg.Addresses[0] != "203.0.113.7" {
		t.Fatalf("%+v", tg)
	}
}

// The check against a fake DNS server: CNAME or A record, then the TXT.
func TestCheck(t *testing.T) {
	ns, err := fakedns.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer ns.Close()
	r := domains.NewResolver(ns.Addr)
	ctx := context.Background()
	target := domains.Target{CNAME: "cname.apps.acme.test", Addresses: []string{"203.0.113.7"}}
	ns.SetA("cname.apps.acme.test", "198.51.100.1")
	const tok = "ployd-token"

	check := func(host string) domains.Result { return domains.Check(ctx, r, target, host, tok) }

	if res := check("www.acme.com"); res.Verification != domains.PendingDNS || res.Temporary {
		t.Fatalf("no records: %+v", res)
	}
	// A CNAME somewhere else is not enough.
	ns.SetCNAME("www.acme.com", "elsewhere.net")
	ns.SetA("elsewhere.net", "192.0.2.9")
	if res := check("www.acme.com"); res.Verification != domains.PendingDNS {
		t.Fatalf("CNAME elsewhere: %+v", res)
	}
	ns.SetCNAME("www.acme.com", "cname.apps.acme.test")
	if res := check("www.acme.com"); res.Verification != domains.PendingOwnership {
		t.Fatalf("CNAME, no TXT: %+v", res)
	}
	ns.SetTXT("_ployd-challenge.www.acme.com", "another-project")
	if res := check("www.acme.com"); res.Verification != domains.PendingOwnership {
		t.Fatalf("wrong TXT: %+v", res)
	}
	ns.SetTXT("_ployd-challenge.www.acme.com", "v=spf1", tok)
	if res := check("www.acme.com"); res.Verification != domains.Verified {
		t.Fatalf("CNAME + TXT: %+v", res)
	}
	// An apex A record to the configured address, or to what the CNAME
	// target resolves to.
	ns.SetA("acme.com", "203.0.113.7")
	ns.SetTXT("_ployd-challenge.acme.com", tok)
	if res := check("acme.com"); res.Verification != domains.Verified {
		t.Fatalf("A to the gateway address: %+v", res)
	}
	ns.SetA("shop.acme.com", "198.51.100.1")
	ns.SetTXT("_ployd-challenge.shop.acme.com", tok)
	if res := check("shop.acme.com"); res.Verification != domains.Verified {
		t.Fatalf("A to the target's address: %+v", res)
	}
	ns.SetA("other.acme.com", "192.0.2.10")
	ns.SetTXT("_ployd-challenge.other.acme.com", tok)
	if res := check("other.acme.com"); res.Verification != domains.PendingDNS {
		t.Fatalf("A elsewhere: %+v", res)
	}
	// A dead nameserver is temporary: nothing learnt.
	dead := domains.NewResolver("127.0.0.1:1")
	if res := domains.Check(ctx, dead, target, "www.acme.com", tok); !res.Temporary {
		t.Fatalf("dead nameserver: %+v", res)
	}
}
