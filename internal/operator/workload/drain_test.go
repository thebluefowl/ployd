// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package workload

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// inflightServer plays the preload's listener: GET answers the next of
// counts (the last one repeats), POST /__ployd/drain is recorded.
type inflightServer struct {
	*httptest.Server
	mu      sync.Mutex
	counts  []int
	drained atomic.Bool
	gets    atomic.Int32
}

func newInflightServer(t *testing.T, counts ...int) *inflightServer {
	s := &inflightServer{counts: counts}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == DrainPath:
			s.drained.Store(true)
		case r.Method == http.MethodGet && r.URL.Path == InflightPath:
			s.gets.Add(1)
			s.mu.Lock()
			n := s.counts[0]
			if len(s.counts) > 1 {
				s.counts = s.counts[1:]
			}
			s.mu.Unlock()
			_ = json.NewEncoder(w).Encode(Inflight{Inflight: n, WaitUntil: n})
			return
		default:
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"inflight":0}`))
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *inflightServer) port(t *testing.T) string {
	_, p, err := net.SplitHostPort(s.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// runDrain runs the preStop program with the image's node, as the kubelet
// does (exec in the app container), and returns how long it took.
func runDrain(t *testing.T, port string, minS, maxS int64) (time.Duration, string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	cmd := exec.Command(node, "-e", drainScript(minS, maxS)) //nolint:gosec // the test's own script
	cmd.Env = []string{"PLOYD_INFLIGHT_PORT=" + port}
	start := time.Now()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("drain script: %v\n%s", err, out)
	}
	return time.Since(start), string(out)
}

// WP-16: the preStop hook marks the pod draining and waits until its
// pending work is done.
func TestDrainScriptWaitsForPendingWork(t *testing.T) {
	s := newInflightServer(t, 2, 2, 1, 0)
	took, out := runDrain(t, s.port(t), 0, 30)
	if !s.drained.Load() {
		t.Error("the pod was not marked draining")
	}
	if s.gets.Load() < 4 {
		t.Errorf("stopped after %d polls (%s), before the work was done:\n%s", s.gets.Load(), took, out)
	}
	if took > 10*time.Second {
		t.Errorf("waited %s after the work was done", took)
	}
	if !strings.Contains(out, "waiting for 2 pending") {
		t.Errorf("log %q", out)
	}
}

func TestDrainScriptStopsAtTheGracePeriod(t *testing.T) {
	s := newInflightServer(t, 5)
	took, out := runDrain(t, s.port(t), 0, 2)
	if took < 2*time.Second || took > 6*time.Second {
		t.Errorf("took %s, want about 2 s", took)
	}
	if !strings.Contains(out, "grace period over with 5 pending") {
		t.Errorf("log %q", out)
	}
}

// No listener (no preload, or the app never served): the old fixed wait.
func TestDrainScriptWithoutListenerKeepsTheMinimum(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(l.Addr().String())
	_ = l.Close()
	took, _ := runDrain(t, port, 2, 30)
	if took < 2*time.Second || took > 6*time.Second {
		t.Errorf("took %s, want the 2 s minimum", took)
	}
}

func TestPreStopDrainBounds(t *testing.T) {
	for _, c := range []struct{ grace, maxS int64 }{{90, 87}, {30, 27}, {6, 5}, {0, 5}} {
		minS, maxS := drainSeconds(c.grace)
		if minS != MinDrainSeconds || maxS != c.maxS {
			t.Errorf("grace %d: %d..%d, want %d..%d", c.grace, minS, maxS, MinDrainSeconds, c.maxS)
		}
	}
	h := preStopDrain(90)
	if h.Exec == nil || h.Exec.Command[0] != "node" || h.Exec.Command[1] != "-e" ||
		!strings.Contains(h.Exec.Command[2], "start + 87 * 1000") || !strings.Contains(h.Exec.Command[2], "9464") {
		t.Errorf("preStop %+v", h)
	}
}

func pod(name, ip string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.PodStatus{Phase: phase, PodIP: ip}}
}

func TestInflightProbe(t *testing.T) {
	s := newInflightServer(t, 3)
	port, _ := strconv.Atoi(s.port(t))
	p := InflightProbe{Port: port}
	pods := []client.Object{pod("a", "127.0.0.1", corev1.PodRunning), pod("b", "127.0.0.1", corev1.PodRunning),
		pod("pending", "127.0.0.1", corev1.PodPending), pod("noip", "", corev1.PodRunning)}
	n, err := p.Pending(context.Background(), pods)
	if err != nil || n != 6 {
		t.Fatalf("pending %d %v, want 6 (two running pods with 3 each)", n, err)
	}

	// A pod that is not listening counts zero.
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	closed := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	n, err = InflightProbe{Port: closed}.Pending(context.Background(), pods[:1])
	if err != nil || n != 0 {
		t.Fatalf("not listening: %d %v", n, err)
	}

	// A pod that answers with an error is not guessed at.
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no", http.StatusInternalServerError)
	}))
	defer bad.Close()
	if _, err := (InflightProbe{Port: bad.Listener.Addr().(*net.TCPAddr).Port}).Pending(context.Background(), pods[:1]); err == nil {
		t.Fatal("an error answer was taken as zero")
	}
}

// The preStop program against the real preload (packages/functions/preload)
// in a Node process whose request handed 3 s of work to waitUntil the way
// @vercel/functions does: the drain ends only after the work is done.
func TestDrainScriptAgainstThePreload(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	inflightPort := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	_ = l.Close()
	app := `const http = require("node:http");
const s = http.createServer((req, res) => {
  const ctx = globalThis[Symbol.for("@vercel/request-context")]?.get?.() ?? {};
  ctx.waitUntil(new Promise((r) => setTimeout(() => { console.log("work done"); r(); }, 3000)));
  res.end("queued");
});
s.listen(0, "127.0.0.1", () => console.log("port " + s.address().port));`
	cmd := exec.Command(node, "-e", app) //nolint:gosec // the test's own app
	cmd.Env = []string{"NODE_OPTIONS=--require ../../../packages/functions/preload/index.cjs", "PLOYD_INFLIGHT_PORT=" + inflightPort}
	var out syncBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	var appPort string
	for deadline := time.Now().Add(10 * time.Second); appPort == ""; {
		if time.Now().After(deadline) {
			t.Fatalf("app did not start: %s", out.String())
		}
		if i := strings.Index(out.String(), "port "); i >= 0 {
			appPort = strings.Fields(out.String()[i+5:])[0]
		}
		time.Sleep(20 * time.Millisecond)
	}
	res, err := http.Get("http://127.0.0.1:" + appPort + "/") //nolint:noctx // test
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	took, log := runDrain(t, inflightPort, 0, 30)
	if !strings.Contains(out.String(), "work done") {
		t.Fatalf("drain ended after %s before the waitUntil work was done:\n%s\napp: %s", took, log, out.String())
	}
	if took < 2*time.Second || took > 8*time.Second {
		t.Errorf("drain took %s, want about 3 s", took)
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
