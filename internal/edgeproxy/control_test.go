// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"strings"
	"testing"
	"time"

	pb "github.com/thebluefowl/ployd/internal/edge/v1"
)

// The control stream against an in-process ployd-api stand-in: bearer
// token, Hello first, snapshot, a pointer swap visible on every replica
// within 1 s, Ack and Traffic up, and reconnecting after the stream drops.
func TestStreamSwapsPointerWithinASecondOnEveryReplica(t *testing.T) {
	s := newStore()
	var keys []string
	for _, name := range []string{"a", "b"} {
		keys = append(keys, s.release(rel(name), files{"/index.html": "<html><head></head>release " + name + "</html>"}, nil, nil))
	}
	snap := snapshot(1, spaRoute("swap.test", "env_swap", keys[0]))
	snap.Settings = &pb.EdgeSettings{TrafficReportSeconds: 1}
	api := &fakeAPI{token: "edge-token-123", snapshot: snap}
	url := startAPI(t, api)
	newReplica := func() *Edge {
		e, err := New(t.Context(), Config{Store: s, MemoryBytes: 1 << 20})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(e.Close)
		return e
	}

	// A replica with the wrong token gets nothing.
	intruder := newReplica()
	startControl(t, intruder, url, "wrong", "intruder")

	var edges []*Edge
	for _, id := range []string{"edge-0", "edge-1"} {
		e := newReplica()
		startControl(t, e, url, "edge-token-123", id)
		edges = append(edges, e)
	}
	body := func(e *Edge) string { return get(e, "swap.test", "/").body }
	for _, e := range edges {
		eventually(t, "the first snapshot", 5*time.Second, func() bool { return strings.Contains(body(e), "release a") })
	}
	eventually(t, "both Acks of revision 1", 2*time.Second, func() bool {
		return api.count(func() (n int) {
			for _, a := range api.acks {
				if a.rev == 1 {
					n++
				}
			}
			return
		}) == 2
	})
	api.mu.Lock()
	ids := map[string]bool{}
	for _, h := range api.hellos {
		ids[h.ReplicaId] = true
		if h.Version == "" {
			t.Error("Hello without a version")
		}
	}
	rejected := api.rejected
	api.mu.Unlock()
	if !ids["edge-0"] || !ids["edge-1"] || ids["intruder"] || rejected < 1 {
		t.Errorf("hellos %v, rejected %d", ids, rejected)
	}
	if intruder.Routes.Current().Get("swap.test") != nil {
		t.Error("the intruder got the route map")
	}

	// The pointer swap.
	sent := time.Now()
	api.broadcast(&pb.SessionResponse{Msg: &pb.SessionResponse_Update{Update: &pb.RouteUpdate{
		Revision: 2, Hostname: "swap.test", Route: spaRoute("swap.test", "env_swap", keys[1], keys[0]),
	}}})
	for _, e := range edges {
		eventually(t, "the swap", time.Second, func() bool { return strings.Contains(body(e), "release b") })
	}
	if took := time.Since(sent); took >= time.Second {
		t.Errorf("swap took %v", took)
	} else {
		t.Logf("pointer swap visible on both replicas after %v", took)
	}
	eventually(t, "Acks of revision 2", time.Second, func() bool {
		return api.count(func() (n int) {
			for _, a := range api.acks {
				if a.rev == 2 {
					n++
				}
			}
			return
		}) == 2
	})

	// Traffic is reported per environment (interval from the snapshot).
	eventually(t, "a Traffic report", 4*time.Second, func() bool {
		return api.count(func() (n int) {
			for _, tr := range api.traffic {
				for _, env := range tr.Environments {
					if env.EnvironmentId == "env_swap" && env.Requests > 0 {
						n++
					}
				}
			}
			return
		}) > 0
	})

	// The stream drops (ployd-api restarts); replicas keep serving, then
	// reconnect and take the new snapshot.
	api.mu.Lock()
	api.snapshot = snapshot(3, spaRoute("swap.test", "env_swap", keys[0]))
	hellosBefore := len(api.hellos)
	api.mu.Unlock()
	api.dropStreams()
	for _, e := range edges {
		if !strings.Contains(body(e), "release b") {
			t.Error("a replica stopped serving when the stream dropped")
		}
	}
	for _, e := range edges {
		eventually(t, "the reconnect", 5*time.Second, func() bool { return strings.Contains(body(e), "release a") })
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.hellos) < hellosBefore+2 {
		t.Errorf("%d hellos, want at least %d", len(api.hellos), hellosBefore+2)
	}
	for _, h := range api.hellos[hellosBefore:] {
		mustEq(t, "have_revision", h.HaveRevision, 2)
	}
}

func TestControlBadURLIsRetriedNotFatal(t *testing.T) {
	e := newEdge(t, newStore())
	if _, err := dial(t.Context(), "ftp://x"); err == nil {
		t.Error("a bad scheme was accepted")
	}
	// Nothing listens on port 1: the session fails and RunControl keeps
	// trying until its context ends.
	startControl(t, e, "http://127.0.0.1:1", "t", "r")
	time.Sleep(100 * time.Millisecond)
	mustEq(t, "connected", e.Metrics.controlConnected.Load(), false)
}

func TestApplyWarmsTheManifestOfAnUpdatedRoute(t *testing.T) {
	s := newStore()
	key := s.release(rel("warm"), files{"/index.html": "x"}, nil, nil)
	e := newEdge(t, s)
	rev, ok := e.Apply(&pb.SessionResponse{Msg: &pb.SessionResponse_Update{Update: &pb.RouteUpdate{
		Revision: 5, Hostname: "warm.test", Route: spaRoute("warm.test", "e", key),
	}}})
	mustEq(t, "revision", rev, 5)
	mustEq(t, "acked", ok, true)
	eventually(t, "the manifest to be fetched", 2*time.Second, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.gets[key] == 1
	})
}
