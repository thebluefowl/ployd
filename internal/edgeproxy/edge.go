// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	pb "github.com/thebluefowl/ployd/internal/edge/v1"

	"github.com/thebluefowl/ployd/internal/build/objstore"
	"github.com/thebluefowl/ployd/internal/egress"
)

// Config is what New needs.
type Config struct {
	Store Store
	// StateDir holds the last-known-good route map and the disk cache; ""
	// keeps nothing on disk.
	StateDir string
	// MemoryBytes bounds the in-memory blob cache.
	MemoryBytes int
	// Guard is the outbound guard for proxy rewrites to external URLs;
	// nil refuses them with a 502.
	Guard *egress.Guard
	// Geo puts the client's country on forwarded requests; nil for none.
	Geo *Geo
	// WakeQueue bounds the requests held while previews wake (default
	// DefaultWakeQueue).
	WakeQueue int
}

// New builds the shared state and loads the route map: the disk copy first,
// then routes/current.json when it is newer. It does not wait for the
// control stream (phase 2). The route persister stops when ctx ends or on
// Close.
func New(ctx context.Context, cfg Config) (*Edge, error) {
	m := NewMetrics()
	ctx, cancel := context.WithCancel(ctx)
	e := &Edge{
		stop:     cancel,
		Routes:   NewRoutes(m),
		Content:  NewContent(cfg.Store, cfg.StateDir, cfg.MemoryBytes, m),
		Metrics:  m,
		Upstream: NewUpstream(),
	}
	if cfg.WakeQueue == 0 {
		cfg.WakeQueue = DefaultWakeQueue
	}
	e.Wake = NewWaker(cfg.WakeQueue, m)
	if cfg.Guard != nil {
		e.Proxy = NewProxy(cfg.Guard, 60*time.Second, cfg.Geo)
	}
	if cfg.StateDir != "" {
		if snap := LoadDisk(cfg.StateDir); snap != nil {
			log.Printf("loaded last-known-good route map (revision %d, %d routes) from disk",
				snap.Revision, len(snap.Routes))
			e.Routes.Install(TableFromSnapshot(snap))
		}
		e.persisted = e.Routes.StartPersister(ctx, cfg.StateDir)
	}
	switch loaded, err := e.LoadFromStore(ctx); {
	case err != nil:
		log.Printf("reading %s: %v", RoutesKey, err)
	case loaded:
		log.Printf("loaded %s (revision %d)", RoutesKey, e.Routes.Current().Revision)
	}
	return e, nil
}

// LoadFromStore installs routes/current.json when it is newer than the map
// in use (or there is none). A missing document on a fresh install means an
// empty map, and ready.
func (e *Edge) LoadFromStore(ctx context.Context) (bool, error) {
	b, err := e.Content.store.Get(ctx, RoutesKey)
	if errors.Is(err, objstore.ErrNotFound) {
		if !e.Routes.IsLoaded() {
			log.Printf("no %s yet: starting with an empty route map", RoutesKey)
			e.Routes.Install(TableFromSnapshot(&pb.RouteSnapshot{}))
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	snap, err := ParseRoutesJSON(b)
	if err != nil {
		return false, fmt.Errorf("%s: %w", RoutesKey, err)
	}
	if !e.Routes.IsLoaded() || snap.Revision > e.Routes.Current().Revision {
		e.Routes.Install(TableFromSnapshot(snap))
		return true, nil
	}
	return false, nil
}

// Apply applies one control-stream message and returns the revision it
// carried (ok false when it carried none).
func (e *Edge) Apply(msg *pb.SessionResponse) (revision uint64, ok bool) {
	switch m := msg.GetMsg().(type) {
	case *pb.SessionResponse_Snapshot:
		e.Routes.Install(TableFromSnapshot(m.Snapshot))
		return m.Snapshot.Revision, true
	case *pb.SessionResponse_Update:
		u := m.Update
		e.Routes.Update(u)
		// Fetch the new manifest now, so the first request after the swap
		// does not wait for it.
		if keys := ManifestKeys(u.GetRoute()); len(keys) > 0 && !u.Removed {
			go func() { _, _ = e.Content.Manifest(context.Background(), keys[0]) }()
		}
		return u.Revision, true
	case *pb.SessionResponse_Invalidate:
		if route := e.Routes.Current().Get(NormalizeHost(m.Invalidate.Hostname)); route != nil {
			for _, k := range ManifestKeys(route) {
				e.Content.ForgetManifest(k)
			}
		}
		return m.Invalidate.Revision, true
	case *pb.SessionResponse_WakeResult:
		// Ends (or not) the single-flight wake of a server-app preview.
		e.Wake.Result(m.WakeResult)
	}
	return 0, false
}

// Close stops the route persister and waits for it and for background
// disk-cache writes, so everything served so far survives a restart.
func (e *Edge) Close() {
	e.stop()
	if e.persisted != nil {
		<-e.persisted
	}
	e.Content.Wait()
}
