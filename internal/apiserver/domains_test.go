// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver_test

import (
	"net/http"
	"strings"
	"testing"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/apiserver"
	"github.com/thebluefowl/ployd/internal/domains"
	fakedns "github.com/thebluefowl/ployd/internal/fakes/dns"
)

// WP-17: the domain endpoints and the DNS check against a fake DNS server.
func TestDomains(t *testing.T) {
	ns, err := fakedns.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ns.Close)
	e := newEnvWith(t, func(c *apiserver.Config) {
		c.DomainResolver = domains.NewResolver(ns.Addr)
		c.DomainTarget = domains.TargetConfig{Addresses: []string{"203.0.113.7"}}
	})
	e.allowOrgs("acme")
	repo := e.gh.AddRepo("acme", "web")
	repo2 := e.gh.AddRepo("acme", "shop")
	inst := e.gh.AddInstallation("acme", repo, repo2)
	alice := e.signedIn("alice")
	team := defaultTeam(t, alice)
	p := e.createProject(alice, team.Id, repo, inst)
	p2 := e.createProject(alice, team.Id, repo2, inst)

	var d apiv1.Domain
	if code, b := alice.do("POST", "/projects/"+p.Id+"/domains", map[string]any{"hostname": "WWW.Acme.com"}, &d); code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, b)
	}
	if d.Hostname != "www.acme.com" || d.State != apiv1.DomainStatePendingDns || d.Dns.Target != "cname."+mainDomain ||
		d.Dns.OwnershipRecord != "_ployd-challenge.www.acme.com" || !strings.HasPrefix(d.Dns.OwnershipValue, "ployd-") ||
		d.Dns.Addresses == nil || (*d.Dns.Addresses)[0] != "203.0.113.7" {
		t.Fatalf("created: %+v", d)
	}
	if n := e.count(`SELECT count(*) FROM outbox WHERE kind = 'domain' AND object_id = $1`, d.Id); n != 1 {
		t.Fatalf("%d outbox rows", n)
	}

	// Acceptance: a hostname claimed by one project is refused for another.
	for _, h := range []string{"www.acme.com", "www.acme.com."} {
		if code, b := alice.do("POST", "/projects/"+p2.Id+"/domains", map[string]any{"hostname": h}, nil); code != http.StatusConflict || errCode(b) != "hostname_taken" {
			t.Fatalf("%s for another project: %d %s", h, code, b)
		}
	}
	// Acceptance: names under the main domain and reserved labels are refused.
	for _, h := range []string{mainDomain, "api." + mainDomain, "www." + mainDomain, "hooks." + mainDomain, "web." + mainDomain} {
		if code, b := alice.do("POST", "/projects/"+p2.Id+"/domains", map[string]any{"hostname": h}, nil); code != http.StatusConflict || errCode(b) != "hostname_reserved" {
			t.Fatalf("%s: %d %s", h, code, b)
		}
	}
	if code, b := alice.do("POST", "/projects/"+p2.Id+"/domains", map[string]any{"hostname": "nodot"}, nil); code != http.StatusBadRequest {
		t.Fatalf("invalid: %d %s", code, b)
	}
	// One token per project: a second domain of p shares it, p2's differs.
	var d2, other apiv1.Domain
	alice.do("POST", "/projects/"+p.Id+"/domains", map[string]any{"hostname": "acme.com"}, &d2)
	alice.do("POST", "/projects/"+p2.Id+"/domains", map[string]any{"hostname": "shop.acme.com"}, &other)
	if d2.Dns.OwnershipValue != d.Dns.OwnershipValue || other.Dns.OwnershipValue == d.Dns.OwnershipValue || other.Id == "" {
		t.Fatalf("tokens: %s %s %s", d.Dns.OwnershipValue, d2.Dns.OwnershipValue, other.Dns.OwnershipValue)
	}

	// An environment holds at most MaxPerEnvironment domains (one HTTPRoute).
	for i := 0; i < domains.MaxPerEnvironment-1; i++ {
		if code, b := alice.do("POST", "/projects/"+p2.Id+"/domains", map[string]any{"hostname": "s" + itoa(i) + ".acme.org"}, nil); code != http.StatusCreated {
			t.Fatalf("domain %d: %d %s", i, code, b)
		}
	}
	if code, b := alice.do("POST", "/projects/"+p2.Id+"/domains", map[string]any{"hostname": "one-too-many.acme.org"}, nil); code != http.StatusConflict {
		t.Fatalf("over the limit: %d %s", code, b)
	}

	verify := func(id string, want apiv1.DomainState) apiv1.Domain {
		t.Helper()
		var v apiv1.Domain
		if code, b := alice.do("POST", "/domains/"+id+"/verify", nil, &v); code != http.StatusOK || v.State != want {
			t.Fatalf("verify %s: %d %s, want %s", id, code, b, want)
		}
		return v
	}
	verify(d.Id, apiv1.DomainStatePendingDns)
	ns.SetA("cname."+mainDomain, "198.51.100.1")
	ns.SetCNAME("www.acme.com", "cname."+mainDomain)
	if v := verify(d.Id, apiv1.DomainStatePendingOwnership); v.Message == nil || v.LastCheckedAt == nil {
		t.Fatalf("pending ownership: %+v", v)
	}
	// Acceptance (API side): without the TXT a domain never verifies, so
	// the operator never gets a verified Domain CR to certify or route.
	ns.SetTXT("_ployd-challenge.www.acme.com", other.Dns.OwnershipValue) // another project's token
	verify(d.Id, apiv1.DomainStatePendingOwnership)
	ns.SetTXT("_ployd-challenge.www.acme.com", d.Dns.OwnershipValue)
	if v := verify(d.Id, apiv1.DomainStatePendingCertificate); v.Message != nil {
		t.Fatalf("verified: %+v", v)
	}
	if n := e.count(`SELECT count(*) FROM events WHERE type = 'domain.verified'`); n != 1 {
		t.Fatalf("%d domain.verified events", n)
	}
	verify(d.Id, apiv1.DomainStatePendingCertificate) // no second event
	// The operator reports the certificate and the listener.
	if _, err := e.store.Pool.Exec(e.ctx, `UPDATE domains SET tls_state = 'issued' WHERE id = $1`, d.Id); err != nil {
		t.Fatal(err)
	}
	var got apiv1.Domain
	alice.do("GET", "/domains/"+d.Id, nil, &got)
	if got.State != apiv1.DomainStateActive {
		t.Fatalf("active: %+v", got)
	}
	// The scheduled check of everything: the apex A record to the gateway
	// address verifies too.
	ns.SetA("acme.com", "203.0.113.7")
	ns.SetTXT("_ployd-challenge.acme.com", d.Dns.OwnershipValue)
	if err := e.api.DomainChecker().CheckAll(e.ctx); err != nil {
		t.Fatal(err)
	}
	var list struct{ Items []apiv1.Domain }
	alice.do("GET", "/projects/"+p.Id+"/domains", nil, &list)
	if len(list.Items) != 2 || list.Items[0].Hostname != "acme.com" || list.Items[0].State != apiv1.DomainStatePendingCertificate ||
		list.Items[1].State != apiv1.DomainStateActive {
		t.Fatalf("list: %+v", list.Items)
	}
	// An active domain whose DNS moves away fails and leaves the route.
	ns.SetCNAME("www.acme.com", "elsewhere.net")
	if v := verify(d.Id, apiv1.DomainStateError); v.Message == nil || !strings.Contains(*v.Message, "does not") {
		t.Fatalf("failed: %+v", v)
	}
	if n := e.count(`SELECT count(*) FROM domains WHERE id = $1 AND tls_state = 'pending'`, d.Id); n != 1 {
		t.Fatal("a failed domain keeps its certificate state")
	}
	// Back again: verified, and through the certificate step once more.
	ns.SetCNAME("www.acme.com", "cname."+mainDomain)
	verify(d.Id, apiv1.DomainStatePendingCertificate)
	var evs struct {
		Items []map[string]any `json:"items"`
	}
	alice.do("GET", "/events?project="+p.Id, nil, &evs)
	seen := map[string]int{}
	for _, ev := range evs.Items {
		if typ, _ := ev["type"].(string); strings.HasPrefix(typ, "domain.") {
			validateEvent(t, ev)
			seen[typ]++
		}
	}
	if seen["domain.verified"] != 3 || seen["domain.failed"] != 1 {
		t.Fatalf("events: %v", seen)
	}

	// Another team's member does not see the domain.
	carol := e.signedIn("carol")
	cu, _ := e.store.Users.GetByGithubLogin(e.ctx, "carol")
	if err := e.store.Memberships.Remove(e.ctx, cu.ID, team.Id); err != nil {
		t.Fatal(err)
	}
	if code, _ := carol.do("GET", "/domains/"+d.Id, nil, nil); code != http.StatusNotFound {
		t.Fatalf("outsider: %d", code)
	}

	// Delete: the row goes, the operator is told.
	if code, b := alice.do("DELETE", "/domains/"+d.Id, nil, nil); code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", code, b)
	}
	if code, _ := alice.do("GET", "/domains/"+d.Id, nil, nil); code != http.StatusNotFound {
		t.Fatalf("deleted: %d", code)
	}
	if n := e.count(`SELECT count(*) FROM outbox WHERE kind = 'domain' AND object_id = $1`, d.Id); n < 2 {
		t.Fatalf("%d outbox rows after delete", n)
	}
	// The hostname is free again, for the other project.
	alice.do("DELETE", "/domains/"+other.Id, nil, nil)
	if code, b := alice.do("POST", "/projects/"+p2.Id+"/domains", map[string]any{"hostname": "www.acme.com"}, nil); code != http.StatusCreated {
		t.Fatalf("reclaim: %d %s", code, b)
	}
}
