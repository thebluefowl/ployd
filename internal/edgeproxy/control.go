// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"

	pb "github.com/thebluefowl/ployd/internal/edge/v1"
	"github.com/thebluefowl/ployd/internal/version"
)

// The client side of the edge control stream (contracts/edge.proto): one
// bidirectional stream to ployd-api, a bearer token on it, Hello first,
// then snapshots and updates down and Ack and Traffic up. Reconnects with
// jittered exponential backoff. While the stream is down, the replica keeps
// serving the map it has and re-reads routes/current.json now and then.

const (
	minBackoff = 250 * time.Millisecond
	maxBackoff = 30 * time.Second
	storePoll  = 30 * time.Second
	// defaultReportEvery is the Traffic report interval when the route
	// snapshot's settings name none.
	defaultReportEvery = 10 * time.Second
)

// ControlConfig is how to reach ployd-api.
type ControlConfig struct {
	// URL is e.g. http://ployd-api.ployd-system:9090 (https:// uses TLS).
	URL       string
	Token     string
	ReplicaID string
}

// jitter is 50% to 100% of d.
func jitter(d time.Duration) time.Duration {
	return d/2 + time.Duration(rand.Float64()*float64(d)/2) //nolint:gosec // jitter, not security
}

// RunControl runs the control stream until ctx ends.
func (e *Edge) RunControl(ctx context.Context, cfg ControlConfig) {
	backoff := minBackoff
	for ctx.Err() == nil {
		err := e.session(ctx, cfg, &backoff)
		e.Metrics.controlConnected.Store(false)
		if err != nil && ctx.Err() == nil {
			log.Printf("control stream: %v; retrying in ~%v", err, backoff)
		}
		select {
		case <-time.After(jitter(backoff)):
		case <-ctx.Done():
			return
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

// PollStore re-reads routes/current.json every 30 s while the stream is
// down.
func (e *Edge) PollStore(ctx context.Context) {
	t := time.NewTicker(storePoll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if e.Metrics.controlConnected.Load() {
			continue
		}
		if _, err := e.LoadFromStore(ctx); err != nil {
			log.Printf("reading %s: %v", RoutesKey, err)
		}
	}
}

func dial(ctx context.Context, url string) (*grpc.ClientConn, error) {
	var creds credentials.TransportCredentials
	var target string
	switch {
	case strings.HasPrefix(url, "http://"):
		creds, target = insecure.NewCredentials(), strings.TrimPrefix(url, "http://")
	case strings.HasPrefix(url, "https://"):
		creds, target = credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12}), strings.TrimPrefix(url, "https://")
	default:
		return nil, fmt.Errorf("bad PLOYD_API_GRPC %q: want http:// or https://", url)
	}
	conn, err := grpc.NewClient(strings.TrimRight(target, "/"),
		grpc.WithTransportCredentials(creds),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 15 * time.Second, Timeout: 10 * time.Second, PermitWithoutStream: true}))
	if err != nil {
		return nil, err
	}
	// Connect within 5 s or give up (the stream open would otherwise wait
	// for it indefinitely).
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn.Connect()
	for s := conn.GetState(); s != connectivity.Ready; s = conn.GetState() {
		if s == connectivity.TransientFailure || !conn.WaitForStateChange(cctx, s) {
			_ = conn.Close()
			return nil, fmt.Errorf("connecting to %s failed", url)
		}
	}
	return conn, nil
}

func (e *Edge) session(ctx context.Context, cfg ControlConfig, backoff *time.Duration) error {
	conn, err := dial(ctx, cfg.URL)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithCancel(metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+cfg.Token))
	defer cancel()
	stream, err := pb.NewEdgeControlServiceClient(conn).Session(ctx)
	if err != nil {
		return fmt.Errorf("opening session: %w", err)
	}
	if err := stream.Send(&pb.SessionRequest{Msg: &pb.SessionRequest_Hello{Hello: &pb.Hello{
		ReplicaId: cfg.ReplicaID, Version: version.Version, HaveRevision: e.Routes.Current().Revision,
	}}}); err != nil {
		return fmt.Errorf("opening session: %w", err)
	}

	in := make(chan *pb.SessionResponse)
	recvErr := make(chan error, 1)
	go func() {
		for {
			m, err := stream.Recv()
			if err != nil {
				recvErr <- err
				return
			}
			select {
			case in <- m:
			case <-ctx.Done():
				return
			}
		}
	}()

	e.Metrics.controlConnected.Store(true)
	e.Metrics.controlConnects.Inc()
	log.Printf("control stream to %s open", cfg.URL)
	// Wakes go up this stream until it ends. Only this goroutine sends, so
	// the Waker hands its messages over a channel.
	wakes := make(chan *pb.SessionRequest, 64)
	e.Wake.Connected(wakes, ctx.Done())
	defer e.Wake.Disconnected()

	windowStart := time.Now()
	every := e.reportInterval()
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-recvErr:
			if errors.Is(err, context.Canceled) && ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("stream: %w", err)
		case m := <-in:
			// A message arrived: the stream works, so the next failure
			// starts the backoff from the bottom again.
			*backoff = minBackoff
			if rev, ok := e.Apply(m); ok {
				if err := stream.Send(&pb.SessionRequest{Msg: &pb.SessionRequest_Ack{Ack: &pb.Ack{Revision: rev}}}); err != nil {
					return fmt.Errorf("stream: %w", err)
				}
			}
			if want := e.reportInterval(); want != every {
				every = want
				ticker.Reset(every)
			}
		case msg := <-wakes:
			if err := stream.Send(msg); err != nil {
				return fmt.Errorf("stream: %w", err)
			}
		case <-ticker.C:
			// Requests in the window and, for proxied previews, the
			// requests still in flight (open_connections).
			window := uint32(time.Since(windowStart) / time.Second) //nolint:gosec // a report window is seconds
			windowStart = time.Now()
			err := stream.Send(&pb.SessionRequest{Msg: &pb.SessionRequest_Traffic{Traffic: &pb.Traffic{
				Environments: e.Traffic.Take(), WindowSeconds: window,
			}}})
			if err != nil {
				return fmt.Errorf("stream: %w", err)
			}
		}
	}
}

func (e *Edge) reportInterval() time.Duration {
	if n := e.Routes.Current().Settings.GetTrafficReportSeconds(); n != 0 {
		return time.Duration(n) * time.Second
	}
	return defaultReportEvery
}
