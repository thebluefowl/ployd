// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package preflight

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

// The NetworkPolicy check runs the preflight image itself in two small
// pods: "serve" accepts TCP connections, "probe" dials it and exits 0 when
// the expected outcome is seen (exit code ProbeUnexpected otherwise).

// ProbeUnexpected is the probe's exit code when it did not see the
// expected outcome in time.
const ProbeUnexpected = 3

// Serve accepts TCP connections on addr until ctx ends, answering "ok".
func Serve(ctx context.Context, addr string) error {
	var lc net.ListenConfig
	l, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	go func() { <-ctx.Done(); _ = l.Close() }()
	for {
		conn, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go func() {
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			_, _ = io.WriteString(conn, "ok\n")
		}()
	}
}

// ProbeOptions say what the probe expects.
type ProbeOptions struct {
	Addr string
	// ExpectBlocked: succeed after Consecutive failed dials in a row (a CNI
	// can take a few seconds to program a new policy); otherwise succeed on
	// the first connection that gets the server's "ok".
	ExpectBlocked bool
	Consecutive   int
	DialTimeout   time.Duration
	Interval      time.Duration
	// Log receives one line per attempt.
	Log io.Writer
}

// Probe dials until the expected outcome or ctx ends. It returns nil when
// the expectation was met.
func Probe(ctx context.Context, o ProbeOptions) error {
	if o.Consecutive <= 0 {
		o.Consecutive = 3
	}
	if o.DialTimeout <= 0 {
		o.DialTimeout = 2 * time.Second
	}
	if o.Interval <= 0 {
		o.Interval = time.Second
	}
	if o.Log == nil {
		o.Log = io.Discard
	}
	blocked := 0
	for attempt := 1; ; attempt++ {
		err := dialOK(ctx, o.Addr, o.DialTimeout)
		if err == nil {
			_, _ = fmt.Fprintf(o.Log, "attempt %d: connected to %s\n", attempt, o.Addr)
			blocked = 0
			if !o.ExpectBlocked {
				return nil
			}
		} else {
			_, _ = fmt.Fprintf(o.Log, "attempt %d: blocked: %v\n", attempt, err)
			blocked++
			if o.ExpectBlocked && blocked >= o.Consecutive {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			if o.ExpectBlocked {
				return errors.New("still reachable: connections were not blocked")
			}
			return errors.New("never connected")
		case <-time.After(o.Interval):
		}
	}
}

func dialOK(ctx context.Context, addr string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	buf := make([]byte, 3)
	if _, err := io.ReadFull(conn, buf); err != nil {
		return fmt.Errorf("connected but no answer: %w", err)
	}
	if string(buf) != "ok\n" {
		return fmt.Errorf("unexpected answer %q", buf)
	}
	return nil
}
