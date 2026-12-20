// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	pb "github.com/thebluefowl/ployd/internal/edge/v1"
)

// The wake proxy's bookkeeping (WP-14): requests for a sleeping server-app
// preview are held while ONE Wake per environment is in flight to
// ployd-api (single-flight), and all of them are released together when the
// preview is ready, queued for a cap slot, cannot be woken, or the wake
// timeout passes.
//
// A flight ends when the first of these says so:
//   - a WakeResult (RUNNING: ready; QUEUED: the cap is full; FAILED);
//   - the route map (a RouteUpdate with state RUNNING or QUEUED);
//   - the preview's Service accepting a TCP connection: a ClusterIP Service
//     refuses connections until one of its pods passes readiness, so this
//     releases requests as soon as a pod is ready instead of waiting for the
//     operator, Postgres and the control stream to say so.
//
// The number of held requests is bounded per replica
// (PLOYD_EDGE_WAKE_QUEUE, default 1000); a request over the bound is
// answered at once.

const (
	// DefaultWakeQueue is the default bound on requests held per replica.
	DefaultWakeQueue = 1000
	// defaultWakeTimeout is EdgeSettings.wake_timeout_seconds when unset.
	defaultWakeTimeout = 30 * time.Second
	// probeEvery is how often a flight tries the preview's Service.
	probeEvery   = 200 * time.Millisecond
	probeTimeout = 500 * time.Millisecond
	// awakeGrace: after a flight ends ready, requests go straight to the
	// preview for this long even while the route map still says it sleeps
	// (the RUNNING update may trail the probe by a second or two): no
	// second Wake for them.
	awakeGrace = 30 * time.Second
	// failMemory: after a wake FAILED, requests get the same answer for this
	// long instead of each starting a new Wake.
	failMemory = 5 * time.Second
)

type outcomeKind int

const (
	outcomeReady  outcomeKind = iota + 1 // forward the held requests
	outcomeQueued                        // the preview cap is full
	outcomeFailed                        // cannot be woken
)

// Outcome is how a flight ended.
type Outcome struct {
	Kind outcomeKind
	// Position is the 1-based place in the cap queue (0 when unknown).
	Position uint32
	// Message is ployd-api's, for a failure.
	Message string
}

// wakeTarget is the preview a request is for.
type wakeTarget struct {
	environmentID string
	hostname      string
	// service is the preview's Service ("host:port"), probed while waiting;
	// "" when the route names none.
	service string
}

// flight is one wake in progress. done is closed when it ends; outcome is
// set before that, and stays nil when the flight timed out.
type wakeFlight struct {
	requestID string
	hostname  string
	started   time.Time
	done      chan struct{}
	outcome   *Outcome
}

// Waker holds single-flight wakes and the bounded hold queue of one
// replica.
type Waker struct {
	metrics *Metrics
	limit   atomic.Int64
	held    atomic.Int64
	seq     atomic.Uint64

	mu      sync.Mutex
	flights map[string]*wakeFlight
	awake   map[string]time.Time
	failed  map[string]failure
	out     chan<- *pb.SessionRequest // nil while the stream is down
	outGone <-chan struct{}
}

type failure struct {
	at  time.Time
	msg string
}

// NewWaker returns a Waker holding at most limit requests.
func NewWaker(limit int, m *Metrics) *Waker {
	w := &Waker{
		metrics: m,
		flights: map[string]*wakeFlight{},
		awake:   map[string]time.Time{},
		failed:  map[string]failure{},
	}
	w.limit.Store(int64(limit))
	return w
}

// Limit is the bound on held requests.
func (w *Waker) Limit() int { return int(w.limit.Load()) }

// SetLimit changes the bound (configuration).
func (w *Waker) SetLimit(n int) { w.limit.Store(int64(n)) }

// Held is the requests held now.
func (w *Waker) Held() int { return int(w.held.Load()) }

// Hold takes a slot in the hold queue; ok is false when it is full. Call
// release when the request is no longer held.
func (w *Waker) Hold() (release func(), ok bool) {
	if w.held.Add(1) > w.limit.Load() {
		w.held.Add(-1)
		w.metrics.wakeQueueFull.Inc()
		return nil, false
	}
	w.metrics.wakeHeld.Inc()
	return func() {
		w.held.Add(-1)
		w.metrics.wakeHeld.Dec()
	}, true
}

// RecentlyAwake reports whether a flight for env ended ready in the last
// few seconds.
func (w *Waker) RecentlyAwake(env string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	t, ok := w.awake[env]
	if ok && time.Since(t) >= awakeGrace {
		delete(w.awake, env)
		return false
	}
	return ok
}

// resolved is a flight that already ended with o.
func resolved(o Outcome) *wakeFlight {
	f := &wakeFlight{done: make(chan struct{}), outcome: &o}
	close(f.done)
	return f
}

// Join joins the flight for the target's environment, starting one (and
// sending its Wake) when there is none, or only one older than timeout.
func (w *Waker) Join(routes *Routes, t wakeTarget, timeout time.Duration) *wakeFlight {
	if w.RecentlyAwake(t.environmentID) {
		return resolved(Outcome{Kind: outcomeReady})
	}
	w.mu.Lock()
	if f, ok := w.failed[t.environmentID]; ok {
		if time.Since(f.at) < failMemory {
			w.mu.Unlock()
			return resolved(Outcome{Kind: outcomeFailed, Message: f.msg})
		}
		delete(w.failed, t.environmentID)
	}
	if f, ok := w.flights[t.environmentID]; ok && time.Since(f.started) < timeout {
		w.mu.Unlock()
		return f
	}
	f := &wakeFlight{
		requestID: t.environmentID + "-" + strconv.FormatUint(w.seq.Add(1), 10),
		hostname:  t.hostname,
		started:   time.Now(),
		done:      make(chan struct{}),
	}
	w.flights[t.environmentID] = f
	w.mu.Unlock()
	w.sendWake(t.environmentID, f)
	go w.watch(routes, t, f, timeout)
	return f
}

// Wait waits for f's outcome for up to timeout; nil when it expired (or
// ctx ended) without one.
func (w *Waker) Wait(ctx context.Context, f *wakeFlight, timeout time.Duration) *Outcome {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-f.done:
		return f.outcome
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return nil
	}
}

func (w *Waker) sendWake(env string, f *wakeFlight) {
	w.mu.Lock()
	out, gone := w.out, w.outGone
	w.mu.Unlock()
	if out == nil {
		return // sent when the control stream (re)connects
	}
	msg := &pb.SessionRequest{Msg: &pb.SessionRequest_Wake{Wake: &pb.Wake{
		EnvironmentId: env, Hostname: f.hostname, RequestId: f.requestID,
	}}}
	go func() {
		select {
		case out <- msg:
			w.metrics.wakesSent.Inc()
		case <-gone:
		}
	}()
}

// Connected tells the Waker the control stream is up: Wakes go through out
// until gone is closed. Flights still waiting send theirs (again) now,
// since ployd-api may never have got them.
func (w *Waker) Connected(out chan<- *pb.SessionRequest, gone <-chan struct{}) {
	w.mu.Lock()
	w.out, w.outGone = out, gone
	pending := make(map[string]*wakeFlight, len(w.flights))
	for env, f := range w.flights {
		pending[env] = f
	}
	w.mu.Unlock()
	for env, f := range pending {
		w.sendWake(env, f)
	}
}

// Disconnected tells the Waker the control stream is down.
func (w *Waker) Disconnected() {
	w.mu.Lock()
	w.out, w.outGone = nil, nil
	w.mu.Unlock()
}

// Result applies a WakeResult from ployd-api.
func (w *Waker) Result(r *pb.WakeResult) {
	var o Outcome
	switch r.Outcome {
	case pb.WakeOutcome_WAKE_OUTCOME_RUNNING:
		o = Outcome{Kind: outcomeReady}
	case pb.WakeOutcome_WAKE_OUTCOME_QUEUED:
		o = Outcome{Kind: outcomeQueued, Position: r.QueuePosition}
	case pb.WakeOutcome_WAKE_OUTCOME_FAILED:
		o = Outcome{Kind: outcomeFailed, Message: r.Message}
	default:
		// WAKING: keep holding until the route map or the probe says it
		// is up.
		return
	}
	w.resolve(r.EnvironmentId, r.RequestId, o)
}

// resolve ends the flight of env (only the one requestID names, when it is
// not empty).
func (w *Waker) resolve(env, requestID string, o Outcome) {
	w.mu.Lock()
	f, ok := w.flights[env]
	if !ok || requestID != "" && requestID != f.requestID {
		w.mu.Unlock()
		return
	}
	delete(w.flights, env)
	if o.Kind == outcomeReady {
		w.awake[env] = time.Now()
	}
	if o.Kind == outcomeFailed {
		w.failed[env] = failure{time.Now(), o.Message}
	}
	w.mu.Unlock()
	f.outcome = &o
	close(f.done)
}

// expire drops a flight that timed out, if it is still that one.
func (w *Waker) expire(env string, f *wakeFlight) {
	w.mu.Lock()
	if w.flights[env] != f {
		w.mu.Unlock()
		return
	}
	delete(w.flights, env)
	w.mu.Unlock()
	w.metrics.wakeTimeouts.Inc()
	close(f.done)
}

func (w *Waker) inFlight(env string, f *wakeFlight) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.flights[env] == f
}

// routeOutcome is what the route map says about a held preview, if it ends
// the wait.
func routeOutcome(t *RouteTable, target wakeTarget) *Outcome {
	r := t.Get(target.hostname)
	if r == nil || r.EnvironmentId != target.environmentID {
		return nil
	}
	s := r.GetServer()
	if s == nil {
		return nil
	}
	switch s.State {
	case pb.ServerState_SERVER_STATE_RUNNING:
		return &Outcome{Kind: outcomeReady}
	case pb.ServerState_SERVER_STATE_QUEUED:
		return &Outcome{Kind: outcomeQueued}
	}
	return nil
}

func probe(ctx context.Context, service string) bool {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	c, err := (&net.Dialer{}).DialContext(ctx, "tcp", service)
	if err != nil {
		return false
	}
	defer func() { _ = c.Close() }()
	// Redialling a free local port can connect the socket to itself (TCP
	// simultaneous open); that is not the app answering.
	return c.LocalAddr().String() != c.RemoteAddr().String()
}

// watch ends the flight from the route map or the probe, or lets it expire.
func (w *Waker) watch(routes *Routes, t wakeTarget, f *wakeFlight, timeout time.Duration) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for {
		changed := routes.Changed()
		if !w.inFlight(t.environmentID, f) {
			return
		}
		if o := routeOutcome(routes.Current(), t); o != nil {
			w.resolve(t.environmentID, f.requestID, *o)
			return
		}
		if t.service != "" && probe(ctx, t.service) {
			w.resolve(t.environmentID, f.requestID, Outcome{Kind: outcomeReady})
			return
		}
		select {
		case <-changed:
		case <-time.After(probeEvery):
		case <-deadline.C:
			w.expire(t.environmentID, f)
			return
		}
	}
}

func (o Outcome) String() string {
	return fmt.Sprintf("outcome(%d %d %q)", o.Kind, o.Position, o.Message)
}
