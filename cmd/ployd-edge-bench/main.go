// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Command ployd-edge-bench is the edge latency benchmark (it replaced the Rust edge's benches/serve.rs):
// a local latency benchmark for the claim "p99 under 5 ms for cached assets
// at 5,000 req/s on 1 vCPU". It is not part of the merge gate.
//
//	make bench-edge
//	BENCH_RPS=5000 BENCH_SECS=10 BENCH_CONNS=50 go run ./cmd/ployd-edge-bench
//
// It is a command, not a _test.go benchmark, because the server must run in
// its own process (GOMAXPROCS=1, one core's worth of serving) so the load
// generator does not share the core, and a test binary cannot do that
// cleanly. Run with no argument, it starts itself as `server` with
// GOMAXPROCS=1, then sends load at a fixed rate (open loop, so a slow server
// shows up as latency, not as a lower request rate) measured from the
// scheduled send time. Knobs, as in the Rust bench: BENCH_RPS, BENCH_SECS,
// BENCH_CONNS. Extra: BENCH_CACHE_MB (blob cache, default 64) and
// BENCH_FILL_MB (fill the cache with that much other data first, to measure
// memory with a full cache, as the chart's memoryCacheMB: 256 would) and
// BENCH_TIMER_GRAIN_US: round each client wake-up up to a multiple of this
// many microseconds. The Rust bench's tokio timer ticks at 1 ms, which adds
// up to 1 ms of client-side latency to every sample; set 1000 to give the Go
// client the same handicap when comparing the two.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/thebluefowl/ployd/internal/build/objstore"
	pb "github.com/thebluefowl/ployd/internal/edge/v1"
	"github.com/thebluefowl/ployd/internal/edgeproxy"
)

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return v
	}
	return def
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "server" {
		server()
		return
	}
	orchestrate()
}

// memStore is a read-only in-memory object store.
type memStore map[string][]byte

func (m memStore) Get(_ context.Context, key string) ([]byte, error) {
	if b, ok := m[key]; ok {
		return b, nil
	}
	return nil, objstore.ErrNotFound
}

// hello is what the server tells the orchestrator once it listens.
type hello struct {
	Addr  string   `json:"addr"`
	Paths []string `json:"paths"`
}

// server serves 20 JS assets of 2 to 7.7 KB, as the Rust bench does, until
// its stdin closes.
func server() {
	store := memStore{}
	var paths []string
	files := map[string]any{}
	for i := range 20 {
		body := fmt.Sprintf("/* asset %d */ %s", i, strings.Repeat("x", 2000+i*300))
		hash := hashOf([]byte(body))
		store["blobs/"+hash] = []byte(body)
		p := fmt.Sprintf("/assets/chunk-%d-%s.js", i, hash[:8])
		files[p] = map[string]any{"hash": hash, "size": len(body), "contentType": "text/javascript"}
		paths = append(paths, p)
	}
	const key = "manifests/rel_bench0000000000000000000000.json"
	store[key], _ = json.Marshal(map[string]any{"version": 1, "releaseId": "rel_bench0000000000000000000000",
		"files": files, "routes": []any{}, "headers": []any{}, "redirects": []any{}, "fallback": nil})

	cacheMB := envInt("BENCH_CACHE_MB", 64)
	if fill := envInt("BENCH_FILL_MB", 0); fill > cacheMB {
		fatal(fmt.Errorf("BENCH_FILL_MB %d exceeds BENCH_CACHE_MB %d", fill, cacheMB))
	}
	edge, err := edgeproxy.New(context.Background(), edgeproxy.Config{Store: store, MemoryBytes: cacheMB << 20})
	if err != nil {
		fatal(err)
	}
	edge.Routes.Install(edgeproxy.TableFromSnapshot(&pb.RouteSnapshot{Revision: 1, Routes: []*pb.Route{{
		Hostname: "bench.test",
		Target:   &pb.Route_Spa{Spa: &pb.SpaTarget{ManifestKey: key}},
	}}}))
	fillCache(edge, store, envInt("BENCH_FILL_MB", 0))

	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		fatal(err)
	}
	if err := json.NewEncoder(os.Stdout).Encode(hello{ln.Addr().String(), paths}); err != nil {
		fatal(err)
	}
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		// Go's own count of memory taken from the OS: unlike the kernel's
		// peak RSS it is not lowered by the OS compressing or swapping pages.
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		_ = json.NewEncoder(os.Stdout).Encode(map[string]uint64{"sys": ms.Sys})
		os.Exit(0)
	}()
	fatal((&http.Server{Handler: edge, ReadHeaderTimeout: 10 * time.Second}).Serve(ln))
}

// fillCache loads mb MiB of unrelated 1 MiB blobs into the in-memory cache,
// then forgets them in the store so the cache holds the only copy.
func fillCache(edge *edgeproxy.Edge, store memStore, mb int) {
	rng := rand.NewChaCha8([32]byte{1})
	var keys []string
	for range mb {
		b := make([]byte, 1<<20)
		_, _ = rng.Read(b)
		h := hashOf(b)
		store["blobs/"+h] = b
		keys = append(keys, h)
		if _, err := edge.Content.Blob(context.Background(), h); err != nil {
			fatal(err)
		}
	}
	for _, h := range keys {
		delete(store, "blobs/"+h)
	}
}

func hashOf(b []byte) string { return edgeproxy.BlobHash(b) }

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "ployd-edge-bench:", err)
	os.Exit(1)
}

func orchestrate() {
	rps, secs, conns := envInt("BENCH_RPS", 5000), envInt("BENCH_SECS", 10), envInt("BENCH_CONNS", 50)

	self, err := os.Executable()
	if err != nil {
		fatal(err)
	}
	srv := exec.CommandContext(context.Background(), self, "server") //nolint:gosec // re-executes this binary
	srv.Env = append(os.Environ(), "GOMAXPROCS=1")                   // the last duplicate wins
	srv.Stderr = os.Stderr
	stdin, _ := srv.StdinPipe()
	stdout, _ := srv.StdoutPipe()
	if err := srv.Start(); err != nil {
		fatal(err)
	}
	var h hello
	dec := json.NewDecoder(bufio.NewReader(stdout))
	if err := dec.Decode(&h); err != nil {
		fatal(fmt.Errorf("server did not start: %w", err))
	}

	runtime.GOMAXPROCS(2) // the client's two workers, as in the Rust bench
	lat := load(h, rps, secs, conns)
	_ = stdin.Close()
	var end map[string]uint64
	_ = dec.Decode(&end)
	_ = srv.Wait()

	slices.Sort(lat)
	n := len(lat)
	pct := func(p float64) time.Duration { return lat[min(int(float64(n)*p), n-1)] }
	fmt.Printf("ployd-edge (go) cached assets: %d requests at %d req/s target over %ds, %d connections, server GOMAXPROCS=1\n",
		n, rps, secs, conns)
	fmt.Printf("  p50 %v  p90 %v  p99 %v  p99.9 %v  max %v\n", pct(0.50), pct(0.90), pct(0.99), pct(0.999), lat[n-1])
	if ru, ok := srv.ProcessState.SysUsage().(*syscall.Rusage); ok {
		rss := float64(ru.Maxrss) // bytes on macOS, KiB on Linux
		if runtime.GOOS != "darwin" {
			rss *= 1024
		}
		fmt.Printf("  server peak RSS %.1f MiB, Go runtime Sys %.1f MiB\n", rss/(1<<20), float64(end["sys"])/(1<<20))
	}
}

// load sends rps requests a second over conns keep-alive connections, each
// connection sending one request every conns/rps seconds, staggered over
// one interval. Latency runs from the scheduled send time to the end of the
// body.
func load(h hello, rps, secs, conns int) []time.Duration {
	interval := time.Duration(float64(time.Second) * float64(conns) / float64(rps))
	start := time.Now().Add(200 * time.Millisecond)
	end := start.Add(time.Duration(secs) * time.Second)
	grain := time.Duration(envInt("BENCH_TIMER_GRAIN_US", 0)) * time.Microsecond
	results := make([][]time.Duration, conns)
	var wg sync.WaitGroup
	for c := range conns {
		wg.Go(func() {
			conn, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", h.Addr)
			if err != nil {
				fatal(err)
			}
			defer func() { _ = conn.Close() }()
			br := bufio.NewReader(conn)
			reqs := make([][]byte, len(h.Paths))
			for i, p := range h.Paths {
				reqs[i] = []byte("GET " + p + " HTTP/1.1\r\nHost: bench.test\r\n\r\n")
			}
			out := make([]time.Duration, 0, secs*rps/conns+16)
			next := start.Add(time.Duration(float64(interval) * float64(c) / float64(conns)))
			for i := c; next.Before(end); i++ {
				wake := next
				if grain > 0 {
					wake = start.Add((next.Sub(start) + grain - 1) / grain * grain)
				}
				time.Sleep(time.Until(wake))
				if _, err := conn.Write(reqs[i%len(reqs)]); err != nil {
					fatal(err)
				}
				resp, err := http.ReadResponse(br, nil)
				if err != nil {
					fatal(err)
				}
				if resp.StatusCode != 200 {
					fatal(fmt.Errorf("status %d", resp.StatusCode))
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				out = append(out, time.Since(next))
				next = next.Add(interval)
			}
			results[c] = out
		})
	}
	wg.Wait()
	return slices.Concat(results...)
}
