// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	pb "github.com/thebluefowl/ployd/internal/edge/v1"
)

// Traffic keeps the per-environment numbers of the Traffic report
// (contracts/edge.proto): requests since the last report and, for
// server-app previews the edge proxies (WP-14), how many requests are in
// flight at the end of the window. ployd-api's idle timer never puts a
// preview to sleep while it has some.
type Traffic struct {
	mu   sync.Mutex
	envs map[string]*counts
}

type counts struct {
	requests uint64
	inFlight atomic.Uint32
	// reported: the last report was not all zero, so one more says it went
	// back to 0.
	reported bool
}

// Request counts one request for env.
func (t *Traffic) Request(env string) {
	t.mu.Lock()
	t.counts(env).requests++
	t.mu.Unlock()
}

func (t *Traffic) counts(env string) *counts {
	if t.envs == nil {
		t.envs = map[string]*counts{}
	}
	c := t.envs[env]
	if c == nil {
		c = &counts{}
		t.envs[env] = c
	}
	return c
}

// Start marks a request in flight for env; call the returned function when
// its response has been sent (a stream counts while it is open).
func (t *Traffic) Start(env string) (done func()) {
	t.mu.Lock()
	c := t.counts(env)
	c.inFlight.Add(1)
	t.mu.Unlock()
	return func() { c.inFlight.Add(^uint32(0)) }
}

// InFlight is the requests in flight for env now.
func (t *Traffic) InFlight(env string) uint32 {
	t.mu.Lock()
	defer t.mu.Unlock()
	if c := t.envs[env]; c != nil {
		return c.inFlight.Load()
	}
	return 0
}

// Take is the report since the last call: every environment with requests
// in the window or requests still in flight, sorted by id, and once more
// (all zero) when one has gone quiet, so the control plane sees it return to
// 0. Request counts start again from zero; idle environments are then
// forgotten.
func (t *Traffic) Take() []*pb.EnvironmentTraffic {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []*pb.EnvironmentTraffic
	for id, c := range t.envs {
		requests := c.requests
		c.requests = 0
		open := c.inFlight.Load()
		active := requests > 0 || open > 0
		if active || c.reported {
			out = append(out, &pb.EnvironmentTraffic{EnvironmentId: id, Requests: requests, OpenConnections: open})
		}
		c.reported = active
	}
	// Under the lock no request can start, so a zero stays zero.
	for id, c := range t.envs {
		if !c.reported && c.inFlight.Load() == 0 {
			delete(t.envs, id)
		}
	}
	slices.SortFunc(out, func(a, b *pb.EnvironmentTraffic) int { return strings.Compare(a.EnvironmentId, b.EnvironmentId) })
	return out
}
