// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"testing"

	"google.golang.org/protobuf/proto"

	pb "github.com/thebluefowl/ployd/internal/edge/v1"
)

func TestNormalizeHost(t *testing.T) {
	mustEq(t, "port", NormalizeHost("Web.Apps.Acme.com:443"), "web.apps.acme.com")
	mustEq(t, "dot", NormalizeHost("web.example."), "web.example")
	mustEq(t, "ipv6", NormalizeHost("[::1]:8080"), "::1")
}

func TestParsesTheContractExampleShape(t *testing.T) {
	json := `{
	  "revision": "42",
	  "generatedAt": "2026-12-08T10:00:00Z",
	  "routes": [
	    {"hostname": "Web.apps.acme.com", "teamId": "team_1", "projectId": "prj_1",
	     "environmentId": "env_1", "kind": "ENVIRONMENT_KIND_PRODUCTION", "releaseId": "rel_1",
	     "spa": {"manifestKey": "manifests/rel_01jf3vc12b4c6d8e0f2g4h6j8k.json",
	             "previousManifestKeys": ["manifests/rel_00000000000000000000000000.json"]}},
	    {"hostname": "api.apps.acme.com", "teamId": "t", "projectId": "p", "environmentId": "e",
	     "kind": "ENVIRONMENT_KIND_PREVIEW", "releaseId": "r",
	     "server": {"serviceHost": "web.ployd-t-acme.svc", "servicePort": 3000, "state": "SERVER_STATE_SLEEPING"},
	     "protection": {"enabled": true, "teamId": "t"}}
	  ],
	  "accessKeys": [{"keyId": "k1", "publicKey": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=", "notAfter": "2027-01-01T00:00:00Z"}],
	  "settings": {"authUrl": "https://ployd.acme.com/api/v1/edge/auth"},
	  "somethingNew": 1
	}`
	s, err := ParseRoutesJSON([]byte(json))
	if err != nil {
		t.Fatal(err)
	}
	mustEq(t, "revision", s.Revision, 42)
	mustEq(t, "routes", len(s.Routes), 2)
	mustEq(t, "kind", s.Routes[0].Kind, pb.EnvironmentKind_ENVIRONMENT_KIND_PRODUCTION)
	mustEq(t, "key length", len(s.AccessKeys[0].PublicKey), 32)
	tab := TableFromSnapshot(s)
	r := tab.Get("web.apps.acme.com")
	if r == nil {
		t.Fatal("route not indexed by normalized host")
	}
	mustEq(t, "manifest keys", len(ManifestKeys(r)), 2)

	// Round trip through the disk form.
	b, err := proto.Marshal(tab.ToSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	var back pb.RouteSnapshot
	if err := proto.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	bt := TableFromSnapshot(&back)
	mustEq(t, "round trip routes", len(bt.Routes), 2)
	mustEq(t, "round trip revision", bt.Revision, 42)
}

func TestRoutesJSONNeedsATarget(t *testing.T) {
	if _, err := ParseRoutesJSON([]byte(`{"routes":[{"hostname":"a.test"}]}`)); err == nil {
		t.Error("a route with no target was accepted")
	}
}

func TestUpdatesAddAndRemove(t *testing.T) {
	tab := TableFromSnapshot(&pb.RouteSnapshot{})
	tab = tab.WithUpdate(&pb.RouteUpdate{Revision: 3, Hostname: "A.example", Route: &pb.Route{Hostname: "a.example"}})
	if tab.Get("a.example") == nil {
		t.Fatal("route not added")
	}
	mustEq(t, "revision", tab.Revision, 3)
	tab = tab.WithUpdate(&pb.RouteUpdate{Revision: 4, Hostname: "a.example", Removed: true})
	if tab.Get("a.example") != nil {
		t.Error("route not removed")
	}
}
