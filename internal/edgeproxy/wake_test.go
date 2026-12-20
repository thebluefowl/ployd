// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/thebluefowl/ployd/internal/edge/v1"
)

const (
	wakeHost = "pr-7.preview.test"
	wakeEnv  = "env_wake"
)

type wakeMode int

const (
	onWakeStart  wakeMode = iota // Waking, then the app starts after delay
	onWakeStall                  // Waking, and nothing else happens
	onWakeQueued                 // Queued at position 3
	onWakeFailed                 // Failed
)

// wakeSetup is an edge connected to a stand-in ployd-api, with the preview
// at app (not listening yet unless listening).
type wakeSetup struct {
	edge  *Edge
	api   *fakeAPI
	wakes atomic.Int32
	app   string
}

// serveApp answers `app <path> host=<host> cookie=<cookie>`; /slow takes 1.5 s.
func serveApp(t *testing.T, ln net.Listener) {
	t.Helper()
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			time.Sleep(1500 * time.Millisecond)
		}
		_, _ = fmt.Fprintf(w, "app %s host=%s cookie=%s", r.URL.Path, r.Host, r.Header.Get("Cookie"))
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
}

func newWakeSetup(t *testing.T, mode wakeMode, delay time.Duration, state pb.ServerState, listening bool,
	settings *pb.EdgeSettings, tweak func(*pb.RouteSnapshot)) *wakeSetup {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &wakeSetup{app: ln.Addr().String()}
	if listening {
		serveApp(t, ln)
	} else {
		// A sleeping preview has no socket: the address is taken again
		// when it starts, so the probe is refused until then.
		_ = ln.Close()
	}
	host, portS, _ := net.SplitHostPort(s.app)
	port, _ := strconv.Atoi(portS)
	snap := snapshot(1, &pb.Route{
		Hostname: wakeHost, TeamId: "team_1", ProjectId: "prj_1", EnvironmentId: wakeEnv,
		Kind: pb.EnvironmentKind_ENVIRONMENT_KIND_PREVIEW, ReleaseId: "rel_1",
		Target: &pb.Route_Server{Server: &pb.ServerTarget{
			ServiceHost: host, ServicePort: uint32(port), State: state, RouteTimeoutSeconds: 10, //nolint:gosec // test port
		}},
	})
	snap.Settings = settings
	if tweak != nil {
		tweak(snap)
	}
	s.api = &fakeAPI{token: "tok", snapshot: snap}
	s.api.onWake = func(_ *fakeAPI, out chan<- *pb.SessionResponse, w *pb.Wake) {
		s.wakes.Add(1)
		res := &pb.WakeResult{RequestId: w.RequestId, EnvironmentId: w.EnvironmentId, Outcome: pb.WakeOutcome_WAKE_OUTCOME_WAKING}
		switch mode {
		case onWakeQueued:
			res.Outcome, res.QueuePosition = pb.WakeOutcome_WAKE_OUTCOME_QUEUED, 3
		case onWakeFailed:
			res.Outcome, res.Message = pb.WakeOutcome_WAKE_OUTCOME_FAILED, "environment is <deleted>"
		}
		out <- &pb.SessionResponse{Msg: &pb.SessionResponse_WakeResult{WakeResult: res}}
		if mode == onWakeStart {
			go func() {
				time.Sleep(delay)
				if l, err := net.Listen("tcp", s.app); err == nil {
					serveApp(t, l)
				}
			}()
		}
	}
	url := startAPI(t, s.api)
	e, err := New(t.Context(), Config{Store: newStore(), MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	s.edge = e
	startControl(t, e, url, "tok", "edge-wake")
	eventually(t, "the snapshot", 5*time.Second, func() bool { return e.Routes.Current().Get(wakeHost) != nil })
	// The waker gets the stream's sender right after the snapshot.
	time.Sleep(50 * time.Millisecond)
	return s
}

func wakeSettings(wakeTimeout, report uint32) *pb.EdgeSettings {
	return &pb.EdgeSettings{WakeTimeoutSeconds: wakeTimeout, TrafficReportSeconds: report}
}

func TestHundredFirstRequestsSendExactlyOneWake(t *testing.T) {
	s := newWakeSetup(t, onWakeStart, 400*time.Millisecond, pb.ServerState_SERVER_STATE_SLEEPING, false, wakeSettings(30, 10), nil)
	start := time.Now()
	var wg sync.WaitGroup
	results := make([]got, 100)
	for i := range results {
		wg.Go(func() { results[i] = get(s.edge, wakeHost, fmt.Sprintf("/p%d", i)) })
	}
	wg.Wait()
	for i, r := range results {
		if r.status != 200 || !strings.HasPrefix(r.body, fmt.Sprintf("app /p%d host=%s", i, wakeHost)) {
			t.Fatalf("request %d: %d %s", i, r.status, r.body)
		}
	}
	if time.Since(start) < 400*time.Millisecond || time.Since(start) > 5*time.Second {
		t.Errorf("100 held requests took %v", time.Since(start))
	}
	time.Sleep(200 * time.Millisecond)
	mustEq(t, "wakes at the api", s.wakes.Load(), 1)
	if m := metricsText(t, s.edge); !strings.Contains(m, "ployd_edge_wakes_total 1\n") {
		t.Errorf("metrics: %s", m)
	}
	// Right after, while the route map still says SLEEPING, requests go
	// straight through without another Wake.
	mustEq(t, "again", get(s.edge, wakeHost, "/again").status, 200)
	mustEq(t, "wakes after", s.wakes.Load(), 1)
	mustEq(t, "held", s.edge.Wake.Held(), 0)
}

func TestAWakingPreviewThatAlreadyAnswersIsForwarded(t *testing.T) {
	s := newWakeSetup(t, onWakeStall, 0, pb.ServerState_SERVER_STATE_WAKING, true, wakeSettings(30, 10), nil)
	r := get(s.edge, wakeHost, "/x")
	if r.status != 200 || !strings.HasPrefix(r.body, "app /x") {
		t.Fatalf("%d %s", r.status, r.body)
	}
	time.Sleep(100 * time.Millisecond)
	mustEq(t, "wakes", s.wakes.Load(), 1)
}

func TestTheHoldQueueIsBoundedAndTimesOutWith504(t *testing.T) {
	s := newWakeSetup(t, onWakeStall, 0, pb.ServerState_SERVER_STATE_SLEEPING, false, wakeSettings(2, 10), nil)
	s.edge.Wake.SetLimit(5)
	type res struct {
		status int
		retry  string
		took   time.Duration
	}
	out := make([]res, 8)
	var wg sync.WaitGroup
	for i := range out {
		wg.Go(func() {
			t0 := time.Now()
			r := get(s.edge, wakeHost, "/")
			out[i] = res{r.status, r.h("Retry-After"), time.Since(t0)}
		})
	}
	wg.Wait()
	timeouts, busy := 0, 0
	for _, r := range out {
		switch r.status {
		case 504:
			timeouts++
			if r.took < 1900*time.Millisecond || r.took > 4*time.Second {
				t.Errorf("504 after %v", r.took)
			}
		case 503:
			busy++
			if r.retry == "" || r.took > 500*time.Millisecond {
				t.Errorf("503 retry %q after %v", r.retry, r.took)
			}
		default:
			t.Errorf("status %d", r.status)
		}
	}
	mustEq(t, "timeouts", timeouts, 5)
	mustEq(t, "busy", busy, 3)
	mustEq(t, "wakes", s.wakes.Load(), 1)
	mustEq(t, "held", s.edge.Wake.Held(), 0)
	// The flight's own expiry fires at the same timeout as the holders'
	// waits and can land just after the 504s (its probe may still be
	// dialling), so the timeout counter is read once it has settled.
	var m string
	eventually(t, "the wake timeout counted", time.Second, func() bool {
		m = metricsText(t, s.edge)
		return strings.Contains(m, "ployd_edge_wake_timeouts_total 1\n")
	})
	if !strings.Contains(m, "ployd_edge_wake_queue_full_total 3\n") {
		t.Errorf("missing queue_full_total 3 in %s", m)
	}
	// After the timeout, the next request starts a new flight.
	_ = get(s.edge, wakeHost, "/")
	mustEq(t, "wakes after", s.wakes.Load(), 2)
}

func TestACapFullInstallServesTheQueuedPage(t *testing.T) {
	s := newWakeSetup(t, onWakeQueued, 0, pb.ServerState_SERVER_STATE_SLEEPING, false, wakeSettings(30, 10), nil)
	t0 := time.Now()
	r := get(s.edge, wakeHost, "/")
	if time.Since(t0) > 2*time.Second {
		t.Errorf("took %v", time.Since(t0))
	}
	mustEq(t, "status", r.status, 503)
	mustEq(t, "retry-after", r.h("Retry-After"), "10")
	mustEq(t, "cache-control", r.h("Cache-Control"), "no-store")
	if !strings.HasPrefix(r.h("Content-Type"), "text/html") {
		t.Errorf("content-type %q", r.h("Content-Type"))
	}
	for _, want := range []string{"Preview queued", "number 3", `http-equiv="refresh"`} {
		if !strings.Contains(r.body, want) {
			t.Errorf("page lacks %q: %s", want, r.body)
		}
	}
	mustEq(t, "wakes", s.wakes.Load(), 1)

	// A route already in state QUEUED gets the page without a Wake.
	q := newWakeSetup(t, onWakeStall, 0, pb.ServerState_SERVER_STATE_QUEUED, false, wakeSettings(30, 10), nil)
	r = get(q.edge, wakeHost, "/")
	mustEq(t, "queued status", r.status, 503)
	if !strings.Contains(r.body, "Preview queued") {
		t.Errorf("page: %s", r.body)
	}
	time.Sleep(100 * time.Millisecond)
	mustEq(t, "queued wakes", q.wakes.Load(), 0)
}

func TestAFailedWakeIsSaidAndEscaped(t *testing.T) {
	s := newWakeSetup(t, onWakeFailed, 0, pb.ServerState_SERVER_STATE_SLEEPING, false, wakeSettings(30, 10), nil)
	r := get(s.edge, wakeHost, "/")
	mustEq(t, "status", r.status, 503)
	if !strings.Contains(r.body, "Preview unavailable") || !strings.Contains(r.body, "&lt;deleted&gt;") || strings.Contains(r.body, "<deleted>") {
		t.Errorf("page: %s", r.body)
	}
}

func TestAProtectedPreviewIsGuardedLikeSpaPreviews(t *testing.T) {
	sk, ak := testKey(9, "k1")
	tok := signToken(sk, "k1", wakeHost, "team_1", 4_000_000_000)
	s := newWakeSetup(t, onWakeStart, 0, pb.ServerState_SERVER_STATE_RUNNING, true,
		&pb.EdgeSettings{AuthUrl: "https://ployd.example/api/v1/edge/auth", WakeTimeoutSeconds: 30, TrafficReportSeconds: 10},
		func(snap *pb.RouteSnapshot) {
			snap.Routes[0].Protection = &pb.Protection{Enabled: true, TeamId: "team_1"}
			snap.AccessKeys = []*pb.AccessKey{ak}
		})
	// Anonymous: sent to sign in; the app never sees the request.
	r := get(s.edge, wakeHost, "/secret")
	mustEq(t, "anonymous", r.status, 302)
	if !strings.HasPrefix(r.h("Location"), "https://ployd.example/api/v1/edge/auth?host=") {
		t.Errorf("location %q", r.h("Location"))
	}
	// The sign-in callback sets the cookie on the preview's hostname.
	r = get(s.edge, wakeHost, "/__ployd/auth?token="+tok+"&return=/secret")
	mustEq(t, "callback", r.status, 302)
	mustEq(t, "location", r.h("Location"), "/secret")
	if c := r.h("Set-Cookie"); !strings.Contains(c, tok) || !strings.Contains(c, "HttpOnly") {
		t.Errorf("set-cookie %q", c)
	}
	// With it, the request reaches the app, without Ployd's cookie.
	r = do(s.edge, "GET", wakeHost, "/secret", "Cookie", "__ployd_access="+tok+"; theirs=1")
	if r.status != 200 || !strings.HasPrefix(r.body, "app /secret") || !strings.HasSuffix(r.body, "cookie=theirs=1") {
		t.Fatalf("%d %s", r.status, r.body)
	}
	mustEq(t, "wakes", s.wakes.Load(), 0)
	// A bad token is refused.
	mustEq(t, "bad token", get(s.edge, wakeHost, "/__ployd/auth?token=junk").status, 403)
}

func TestWakeSetupTrafficReportsRequestsAndInFlight(t *testing.T) {
	s := newWakeSetup(t, onWakeStall, 0, pb.ServerState_SERVER_STATE_RUNNING, true, wakeSettings(30, 1), nil)
	for range 3 {
		mustEq(t, "status", get(s.edge, wakeHost, "/").status, 200)
	}
	// One slow request in flight across a report.
	slow := make(chan int, 1)
	go func() { slow <- get(s.edge, wakeHost, "/slow").status }()
	eventually(t, "an in-flight report", 3*time.Second, func() bool {
		return s.api.count(func() (n int) {
			for _, tr := range s.api.traffic {
				for _, e := range tr.Environments {
					if e.EnvironmentId == wakeEnv && e.OpenConnections >= 1 {
						n++
					}
				}
			}
			return
		}) > 0
	})
	mustEq(t, "slow", <-slow, 200)
	var total uint64
	s.api.mu.Lock()
	for _, tr := range s.api.traffic {
		mustEq(t, "window <= 2", tr.WindowSeconds <= 2, true)
		for _, e := range tr.Environments {
			if e.EnvironmentId == wakeEnv {
				total += e.Requests
			}
		}
	}
	s.api.mu.Unlock()
	if total < 4 {
		t.Errorf("requests reported: %d", total)
	}
	mustEq(t, "in flight", s.edge.Traffic.InFlight(wakeEnv), 0)
}

// --- Waker unit tests ---

func newTestWaker(t *testing.T) (*Waker, *Routes, chan *pb.SessionRequest) {
	t.Helper()
	w := NewWaker(DefaultWakeQueue, NewMetrics())
	out := make(chan *pb.SessionRequest, 16)
	w.Connected(out, t.Context().Done())
	return w, NewRoutes(NewMetrics()), out
}

func wakeRoute(env string, state pb.ServerState, service string) *pb.Route {
	host, portS, _ := net.SplitHostPort(service)
	port, _ := strconv.Atoi(portS)
	return &pb.Route{Hostname: env + ".test", EnvironmentId: env, Kind: pb.EnvironmentKind_ENVIRONMENT_KIND_PREVIEW,
		Target: &pb.Route_Server{Server: &pb.ServerTarget{ServiceHost: host, ServicePort: uint32(port), State: state}}} //nolint:gosec // test
}

func target(env string) wakeTarget {
	return wakeTarget{environmentID: env, hostname: env + ".test", service: "127.0.0.1:1"}
}

func TestWakerOneFlightPerEnvironmentAndAResultEndsIt(t *testing.T) {
	w, routes, out := newTestWaker(t)
	f1 := w.Join(routes, target("e1"), 30*time.Second)
	f2 := w.Join(routes, target("e1"), 30*time.Second)
	if f1 != f2 {
		t.Error("two flights for one environment")
	}
	var sent *pb.Wake
	select {
	case m := <-out:
		sent = m.GetWake()
	case <-time.After(time.Second):
		t.Fatal("no wake sent")
	}
	mustEq(t, "env", sent.EnvironmentId, "e1")
	// A Waking result does not end the flight; Ready is the route map's job.
	w.Result(&pb.WakeResult{RequestId: sent.RequestId, EnvironmentId: "e1", Outcome: pb.WakeOutcome_WAKE_OUTCOME_WAKING})
	select {
	case <-f1.done:
		t.Fatal("a Waking result ended the flight")
	default:
	}
	w.Result(&pb.WakeResult{RequestId: sent.RequestId, EnvironmentId: "e1", Outcome: pb.WakeOutcome_WAKE_OUTCOME_FAILED, Message: "boom"})
	o := w.Wait(t.Context(), f1, time.Second)
	if o == nil || o.Kind != outcomeFailed || o.Message != "boom" {
		t.Fatalf("outcome %+v", o)
	}
	// A failure is remembered for a moment, so a retry storm is not
	// forwarded to ployd-api; after it, a new flight starts.
	if o := w.Wait(t.Context(), w.Join(routes, target("e1"), 30*time.Second), time.Second); o == nil || o.Kind != outcomeFailed {
		t.Errorf("failure not remembered: %+v", o)
	}
	time.Sleep(50 * time.Millisecond)
	mustEq(t, "no new wake", len(out), 0)
}

func TestWakerReleasesWhenTheRouteMapSaysRunning(t *testing.T) {
	w, routes, _ := newTestWaker(t)
	routes.Install(TableFromSnapshot(snapshot(1, wakeRoute("e2", pb.ServerState_SERVER_STATE_SLEEPING, "127.0.0.1:1"))))
	f := w.Join(routes, target("e2"), 30*time.Second)
	go func() {
		time.Sleep(50 * time.Millisecond)
		routes.Install(TableFromSnapshot(snapshot(2, wakeRoute("e2", pb.ServerState_SERVER_STATE_RUNNING, "127.0.0.1:1"))))
	}()
	o := w.Wait(t.Context(), f, 5*time.Second)
	if o == nil || o.Kind != outcomeReady {
		t.Fatalf("outcome %+v", o)
	}
	if !w.RecentlyAwake("e2") {
		t.Error("not awake after Ready")
	}
}

func TestWakerReleasesWhenTheServiceAnswers(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	w, routes, _ := newTestWaker(t)
	tg := target("e3")
	tg.service = ln.Addr().String()
	o := w.Wait(t.Context(), w.Join(routes, tg, 30*time.Second), 5*time.Second)
	if o == nil || o.Kind != outcomeReady {
		t.Fatalf("outcome %+v", o)
	}
}

func TestWakerResendsAfterReconnectAndTimesOut(t *testing.T) {
	w, routes, out := newTestWaker(t)
	f := w.Join(routes, target("e4"), 1*time.Second)
	<-out
	w.Disconnected()
	out2 := make(chan *pb.SessionRequest, 4)
	w.Connected(out2, t.Context().Done())
	select {
	case m := <-out2:
		mustEq(t, "resent", m.GetWake().EnvironmentId, "e4")
	case <-time.After(time.Second):
		t.Fatal("wake not resent on the new stream")
	}
	if o := w.Wait(t.Context(), f, 1500*time.Millisecond); o != nil {
		t.Errorf("outcome %+v, want a timeout", o)
	}
	// After the timeout a request starts a new flight.
	if f2 := w.Join(routes, target("e4"), time.Second); f2 == f {
		t.Error("the expired flight was joined")
	}
}

func TestWakerHoldQueueBound(t *testing.T) {
	w := NewWaker(2, NewMetrics())
	r1, ok1 := w.Hold()
	_, ok2 := w.Hold()
	_, ok3 := w.Hold()
	mustEq(t, "first", ok1, true)
	mustEq(t, "second", ok2, true)
	mustEq(t, "third", ok3, false)
	mustEq(t, "held", w.Held(), 2)
	r1()
	_, ok4 := w.Hold()
	mustEq(t, "after release", ok4, true)
}

func metricsText(t *testing.T, e *Edge) string {
	t.Helper()
	rec := httptest.NewRecorder()
	e.AdminHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	b, _ := io.ReadAll(rec.Result().Body)
	return string(b)
}
