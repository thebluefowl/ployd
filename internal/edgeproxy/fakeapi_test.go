// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	pb "github.com/thebluefowl/ployd/internal/edge/v1"
)

// fakeAPI is an in-process ployd-api: bearer token, Hello first, a snapshot,
// and a record of what the edge sends up.
type fakeAPI struct {
	pb.UnimplementedEdgeControlServiceServer
	token  string
	onWake func(a *fakeAPI, out chan<- *pb.SessionResponse, w *pb.Wake)

	mu       sync.Mutex
	snapshot *pb.RouteSnapshot
	streams  []chan *pb.SessionResponse
	hellos   []*pb.Hello
	acks     []ack
	traffic  []*pb.Traffic
	wakes    []*pb.Wake
	rejected int
}

type ack struct {
	replica string
	rev     uint64
}

func (a *fakeAPI) Session(stream grpc.BidiStreamingServer[pb.SessionRequest, pb.SessionResponse]) error {
	md, _ := metadata.FromIncomingContext(stream.Context())
	if v := md.Get("authorization"); len(v) != 1 || v[0] != "Bearer "+a.token {
		a.mu.Lock()
		a.rejected++
		a.mu.Unlock()
		return status.Error(codes.Unauthenticated, "bad token")
	}
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	hello := first.GetHello()
	if hello == nil {
		return status.Error(codes.InvalidArgument, "Hello must come first")
	}
	out := make(chan *pb.SessionResponse, 64)
	a.mu.Lock()
	a.hellos = append(a.hellos, hello)
	out <- &pb.SessionResponse{Msg: &pb.SessionResponse_Snapshot{Snapshot: a.snapshot}}
	a.streams = append(a.streams, out)
	a.mu.Unlock()
	go func() {
		for {
			m, err := stream.Recv()
			if err != nil {
				return
			}
			a.mu.Lock()
			switch {
			case m.GetAck() != nil:
				a.acks = append(a.acks, ack{hello.ReplicaId, m.GetAck().Revision})
			case m.GetTraffic() != nil:
				a.traffic = append(a.traffic, m.GetTraffic())
			case m.GetWake() != nil:
				a.wakes = append(a.wakes, m.GetWake())
			}
			a.mu.Unlock()
			if w := m.GetWake(); w != nil && a.onWake != nil {
				a.onWake(a, out, w)
			}
		}
	}()
	for {
		select {
		case m, ok := <-out:
			if !ok {
				return nil // ployd-api went away
			}
			if err := stream.Send(m); err != nil {
				return err
			}
		case <-stream.Context().Done():
			return nil
		}
	}
}

// broadcast sends msg on every open stream.
func (a *fakeAPI) broadcast(msg *pb.SessionResponse) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, s := range a.streams {
		s <- msg
	}
}

// dropStreams ends every open stream from the server side.
func (a *fakeAPI) dropStreams() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, s := range a.streams {
		close(s)
	}
	a.streams = nil
}

func (a *fakeAPI) count(f func() int) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return f()
}

// startAPI serves a on a loopback port and returns its URL.
func startAPI(t *testing.T, a *fakeAPI) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	pb.RegisterEdgeControlServiceServer(srv, a)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Stop)
	return "http://" + ln.Addr().String()
}

// startControl connects e to the API until the test ends.
func startControl(t *testing.T, e *Edge, url, token, replica string) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { e.RunControl(ctx, ControlConfig{URL: url, Token: token, ReplicaID: replica}); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

// eventually polls cond every few ms until limit, and returns how long it took.
func eventually(t *testing.T, what string, limit time.Duration, cond func() bool) time.Duration {
	t.Helper()
	start := time.Now()
	for time.Since(start) < limit {
		if cond() {
			return time.Since(start)
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
	return 0
}
