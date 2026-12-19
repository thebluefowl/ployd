// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package edgeserver is ployd-api's side of the edge control stream
// (contracts/edge.proto, WP-03 d). It computes the route map from Postgres
// (environments with a current SPA release), sends each ployd-edge replica
// a RouteSnapshot when it connects, pushes a RouteUpdate (and Invalidate)
// to every stream when an event announced on NOTIFY ployd_events changes
// the map, resyncs fully every 30 s, and writes the map to
// routes/current.json in object storage on every change.
package edgeserver

import (
	"context"
	"crypto/subtle"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/thebluefowl/ployd/internal/db"
	edgev1 "github.com/thebluefowl/ployd/internal/edge/v1"
	"github.com/thebluefowl/ployd/internal/previews"
)

// Config configures a Server.
type Config struct {
	// Store is the Postgres store the route map is computed from and whose
	// NOTIFY channel is listened to. Required.
	Store *db.Store
	// Token is the bearer token every edge replica must present
	// (PLOYD_EDGE_TOKEN). Required.
	Token string
	// Objects receives routes/current.json. Nil disables the write.
	Objects ObjectStore
	// Resync is the full-resync period (default 30 s).
	Resync time.Duration
	// Settings is sent in every snapshot (default wake timeout 30 s,
	// traffic report 10 s).
	Settings *edgev1.EdgeSettings
	// AccessKeys verify preview access tokens and share links (sent in
	// every snapshot; internal/previews.Signer).
	AccessKeys []*edgev1.AccessKey
	// PreviewSettings returns the preview cap settings a Wake is decided
	// with (default previews.DefaultSettings).
	PreviewSettings func(context.Context) previews.Settings
	Logger          *slog.Logger
}

// Server implements edgev1.EdgeControlServiceServer.
type Server struct {
	edgev1.UnimplementedEdgeControlServiceServer

	cfg Config
	log *slog.Logger

	mu       sync.Mutex
	routes   map[string]*edgev1.Route
	revision uint64
	loaded   bool
	subs     map[*subscriber]struct{}
	open     map[*subscriber]map[string]uint32 // per replica: environment → open connections
	dirty    bool                              // routes/current.json not yet written for the current map

	kick    chan struct{}
	writeMu sync.Mutex
}

type subscriber struct {
	replica string
	ch      chan *edgev1.SessionResponse
	gone    chan struct{}
	once    sync.Once
	acked   uint64
}

func (s *subscriber) drop() { s.once.Do(func() { close(s.gone) }) }

// subBuffer is how many messages may queue for one replica; a replica that
// falls further behind is disconnected and gets a fresh snapshot when it
// reconnects.
const subBuffer = 256

// New returns a Server. Call Run to load the map and follow changes, and
// Register to serve it.
func New(cfg Config) *Server {
	if cfg.Resync <= 0 {
		cfg.Resync = 30 * time.Second
	}
	if cfg.Settings == nil {
		cfg.Settings = &edgev1.EdgeSettings{WakeTimeoutSeconds: 30, TrafficReportSeconds: 10}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.PreviewSettings == nil {
		cfg.PreviewSettings = func(context.Context) previews.Settings { return previews.DefaultSettings() }
	}
	return &Server{
		cfg:    cfg,
		log:    cfg.Logger.With("component", "edgeserver"),
		routes: map[string]*edgev1.Route{},
		subs:   map[*subscriber]struct{}{},
		open:   map[*subscriber]map[string]uint32{},
		kick:   make(chan struct{}, 1),
	}
}

// Register adds the service to g.
func (s *Server) Register(g *grpc.Server) { edgev1.RegisterEdgeControlServiceServer(g, s) }

// Run loads the route map, then follows NOTIFY ployd_events and resyncs
// every Resync until ctx ends. It returns ctx.Err() on shutdown, or an
// error if the first load fails.
func (s *Server) Run(ctx context.Context) error {
	if err := s.recompute(ctx); err != nil {
		return err
	}
	go s.listen(ctx)
	t := time.NewTicker(s.cfg.Resync)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.kick:
		case <-t.C:
		}
		if err := s.recompute(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("route map recompute failed", "err", err)
		}
	}
}

// Ready reports whether the first route map has been loaded.
func (s *Server) Ready() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loaded
}

// Revision is the current route map revision.
func (s *Server) Revision() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.revision
}

// listen wakes the recompute loop on every NOTIFY; any event may move a
// pointer (deploy.succeeded, release.rolled_back, release.promoted,
// preview.*), and recomputing is one query. Reconnects with backoff.
func (s *Server) listen(ctx context.Context) {
	backoff := 500 * time.Millisecond
	for ctx.Err() == nil {
		err := s.cfg.Store.ListenEvents(ctx, func() {
			backoff = 500 * time.Millisecond
			s.trigger() // catch whatever happened while not listening
		}, func(string) error {
			s.trigger()
			return nil
		})
		if ctx.Err() != nil {
			return
		}
		s.log.Warn("events listener stopped; retrying", "err", err, "in", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 10*time.Second)
	}
}

func (s *Server) trigger() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// nextRevision increases with every change and survives restarts: it is
// at least the wall clock in microseconds. Caller holds s.mu.
func (s *Server) nextRevision() uint64 {
	r := max(s.revision+1, uint64(time.Now().UnixMicro()))
	s.revision = r
	return r
}

// recompute reloads the map, broadcasts the differences and writes
// routes/current.json when anything changed (or an earlier write failed).
func (s *Server) recompute(ctx context.Context) error {
	next, err := LoadRoutes(ctx, s.cfg.Store.Pool)
	if err != nil {
		return err
	}
	s.mu.Lock()
	var msgs []*edgev1.SessionResponse
	hosts := map[string]bool{}
	for h := range s.routes {
		hosts[h] = true
	}
	for h := range next {
		hosts[h] = true
	}
	for h := range hosts {
		old, nw := s.routes[h], next[h]
		if old != nil && nw != nil && proto.Equal(old, nw) {
			continue
		}
		rev := s.nextRevision()
		up := &edgev1.RouteUpdate{Revision: rev, Hostname: h, Route: nw, Removed: nw == nil}
		msgs = append(msgs, &edgev1.SessionResponse{Msg: &edgev1.SessionResponse_Update{Update: up}})
		if nw != nil && old != nil {
			// A new release on the hostname: cached index.html and
			// manifest must go.
			msgs = append(msgs, &edgev1.SessionResponse{Msg: &edgev1.SessionResponse_Invalidate{
				Invalidate: &edgev1.Invalidate{Revision: rev, Hostname: h}}})
		}
	}
	first := !s.loaded
	if first && s.revision == 0 {
		s.nextRevision()
	}
	s.routes = next
	s.loaded = true
	if len(msgs) > 0 || first {
		s.dirty = true
	}
	for sub := range s.subs {
		for _, m := range msgs {
			select {
			case sub.ch <- m:
			default:
				s.log.Warn("edge replica too slow; disconnecting", "replica", sub.replica)
				sub.drop()
				delete(s.subs, sub)
			}
		}
	}
	dirty := s.dirty
	s.mu.Unlock()
	if len(msgs) > 0 {
		s.log.Info("route map changed", "changes", len(msgs), "routes", len(next))
	}
	if dirty {
		return s.writeCurrent(ctx)
	}
	return nil
}

// Snapshot returns the full route map.
func (s *Server) Snapshot() *edgev1.RouteSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotLocked()
}

func (s *Server) snapshotLocked() *edgev1.RouteSnapshot {
	rs := sortedRoutes(s.routes)
	for i, r := range rs {
		rs[i] = proto.Clone(r).(*edgev1.Route)
	}
	return &edgev1.RouteSnapshot{
		Revision:    s.revision,
		Routes:      rs,
		GeneratedAt: timestamppb.Now(),
		Settings:    proto.Clone(s.cfg.Settings).(*edgev1.EdgeSettings),
		AccessKeys:  cloneKeys(s.cfg.AccessKeys),
	}
}

// writeCurrent writes routes/current.json. Writes are serialised and
// always write the newest map, so the object never goes backwards.
func (s *Server) writeCurrent(ctx context.Context) error {
	if s.cfg.Objects == nil {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.Lock()
	snap := s.snapshotLocked()
	s.dirty = false
	s.mu.Unlock()
	b, err := SnapshotJSON(snap)
	if err == nil {
		err = s.cfg.Objects.Put(ctx, RoutesKey, b, "application/json")
	}
	if err != nil {
		s.mu.Lock()
		s.dirty = true // retried on the next recompute
		s.mu.Unlock()
		return err
	}
	return nil
}

// Session implements the edge control stream.
func (s *Server) Session(stream edgev1.EdgeControlService_SessionServer) error {
	if err := s.authorize(stream.Context()); err != nil {
		return err
	}
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	hello := first.GetHello()
	if hello == nil {
		return status.Error(codes.InvalidArgument, "the first message must be Hello")
	}
	sub := &subscriber{replica: hello.GetReplicaId(), ch: make(chan *edgev1.SessionResponse, subBuffer),
		gone: make(chan struct{})}

	s.mu.Lock()
	if !s.loaded {
		s.mu.Unlock()
		return status.Error(codes.Unavailable, "route map not loaded yet")
	}
	snap := s.snapshotLocked()
	s.subs[sub] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.subs, sub)
		mine := s.open[sub]
		delete(s.open, sub)
		var ts []previews.Traffic
		for env := range mine {
			ts = append(ts, previews.Traffic{EnvironmentID: env, OpenConnections: s.openSumLocked(env)})
		}
		s.mu.Unlock()
		// The replica's connections are gone: write what the others still hold.
		if len(ts) > 0 {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := previews.RecordTraffic(ctx, s.cfg.Store.Pool, time.Now(), ts); err != nil {
				s.log.Warn("traffic of a gone replica not recorded", "err", err)
			}
		}
	}()
	log := s.log.With("replica", hello.GetReplicaId(), "version", hello.GetVersion())
	log.Info("edge replica connected", "have_revision", hello.GetHaveRevision(), "revision", snap.GetRevision())

	if err := stream.Send(&edgev1.SessionResponse{Msg: &edgev1.SessionResponse_Snapshot{Snapshot: snap}}); err != nil {
		return err
	}

	// Upstream: Wake, Traffic, Ack. WakeResults go back through out.
	out := make(chan *edgev1.SessionResponse, 16)
	recvErr := make(chan error, 1)
	go func() {
		for {
			m, err := stream.Recv()
			if err != nil {
				recvErr <- err
				return
			}
			switch v := m.GetMsg().(type) {
			case *edgev1.SessionRequest_Ack:
				s.mu.Lock()
				sub.acked = v.Ack.GetRevision()
				s.mu.Unlock()
			case *edgev1.SessionRequest_Wake:
				// Server-app previews: wake under the preview cap
				// (internal/previews); the operator scales it up. Off
				// the receive loop, so a slow wake does not hold up
				// Ack and Traffic.
				go func(w *edgev1.Wake) {
					res, err := WakeWith(stream.Context(), s.cfg.Store, w.GetEnvironmentId(),
						s.cfg.PreviewSettings(stream.Context()))
					if err != nil {
						log.Warn("wake failed", "environment", w.GetEnvironmentId(), "err", err)
						res = &edgev1.WakeResult{EnvironmentId: w.GetEnvironmentId(),
							Outcome: edgev1.WakeOutcome_WAKE_OUTCOME_FAILED, Message: "wake failed"}
					}
					res.RequestId = w.GetRequestId()
					select {
					case out <- &edgev1.SessionResponse{Msg: &edgev1.SessionResponse_WakeResult{WakeResult: res}}:
					case <-stream.Context().Done():
					}
				}(v.Wake)
			case *edgev1.SessionRequest_Traffic:
				// Traffic drives the preview idle timer and keeps previews
				// with open connections awake (internal/previews.Sweep).
				if err := s.recordTraffic(stream.Context(), sub, v.Traffic); err != nil {
					log.Warn("traffic report not recorded", "err", err)
				}
			case *edgev1.SessionRequest_Hello:
			}
		}
	}()

	for {
		select {
		case <-stream.Context().Done():
			return stream.Context().Err()
		case <-sub.gone:
			return status.Error(codes.ResourceExhausted, "replica fell behind; reconnect for a snapshot")
		case err := <-recvErr:
			if errors.Is(err, context.Canceled) {
				return nil
			}
			log.Info("edge replica disconnected", "err", err)
			return nil
		case m := <-sub.ch:
			if err := stream.Send(m); err != nil {
				return err
			}
		case m := <-out:
			if err := stream.Send(m); err != nil {
				return err
			}
		}
	}
}

// recordTraffic stores one replica's report. The environment's open
// connections are the sum over all replicas' latest reports, so one
// replica's zero does not hide another's streams.
func (s *Server) recordTraffic(ctx context.Context, sub *subscriber, t *edgev1.Traffic) error {
	mine := make(map[string]uint32, len(t.GetEnvironments()))
	for _, e := range t.GetEnvironments() {
		if e.GetEnvironmentId() != "" {
			mine[e.GetEnvironmentId()] = e.GetOpenConnections()
		}
	}
	s.mu.Lock()
	s.open[sub] = mine
	ts := make([]previews.Traffic, 0, len(t.GetEnvironments()))
	for _, e := range t.GetEnvironments() {
		if e.GetEnvironmentId() == "" {
			continue
		}
		ts = append(ts, previews.Traffic{EnvironmentID: e.GetEnvironmentId(), Requests: e.GetRequests(),
			OpenConnections: s.openSumLocked(e.GetEnvironmentId())})
	}
	s.mu.Unlock()
	return previews.RecordTraffic(ctx, s.cfg.Store.Pool, time.Now(), ts)
}

// openSumLocked is the open connections of env over every replica. Caller
// holds s.mu.
func (s *Server) openSumLocked(env string) uint32 {
	var n uint32
	for _, m := range s.open {
		n += m[env]
	}
	return n
}

func cloneKeys(ks []*edgev1.AccessKey) []*edgev1.AccessKey {
	out := make([]*edgev1.AccessKey, len(ks))
	for i, k := range ks {
		out[i] = proto.Clone(k).(*edgev1.AccessKey)
	}
	return out
}

// authorize checks `authorization: Bearer <PLOYD_EDGE_TOKEN>` in constant
// time.
func (s *Server) authorize(ctx context.Context) error {
	if s.cfg.Token == "" {
		return status.Error(codes.Unauthenticated, "edge token not configured")
	}
	md, _ := metadata.FromIncomingContext(ctx)
	for _, v := range md.Get("authorization") {
		tok, ok := strings.CutPrefix(v, "Bearer ")
		if !ok {
			tok, ok = strings.CutPrefix(v, "bearer ")
		}
		if ok && subtle.ConstantTimeCompare([]byte(tok), []byte(s.cfg.Token)) == 1 {
			return nil
		}
	}
	return status.Error(codes.Unauthenticated, "bad or missing edge token")
}
