// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package sqliteguard is the SQLite app's single-writer guard (WP-21): the
// sidecar of its one pod takes a coordination.k8s.io Lease before it lets
// Litestream replicate to the environment's replica path, and kills
// Litestream when it can no longer renew it. Two pods (a scale-up, or the
// old pod of a node that is partitioned from the API server) therefore never
// write the same replica path: the old pod stops replicating after
// RenewDeadline, before the Lease can be taken over after Duration.
//
// It also runs a command in the live app pod (exec.go), which is how
// command jobs reach the database.
package sqliteguard

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coordclient "k8s.io/client-go/kubernetes/typed/coordination/v1"

	"github.com/thebluefowl/ployd/internal/operator/workload"
)

// ErrLost means the guard lost the Lease while its child was running.
var ErrLost = errors.New("sqliteguard: lost the lease")

// Guard holds one Lease for as long as its child runs.
type Guard struct {
	Leases coordclient.LeaseInterface
	// Name of the Lease and Holder, the pod's identity.
	Name, Holder string
	// Duration is the Lease's duration: another holder may take it over
	// this long after the last renewal. RenewDeadline (shorter) is how long
	// renewals may fail before the guard gives up; Interval is the retry
	// and renewal period.
	Duration, RenewDeadline, Interval time.Duration
	// Size reports the database file's size for the Lease's annotation
	// (workload.AnnotationDBSize); nil for none.
	Size func() int64
	Now  func() time.Time

	leader atomic.Bool
}

// Leader reports whether the guard holds the Lease now (/leader).
func (g *Guard) Leader() bool { return g.leader.Load() }

func (g *Guard) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

// try takes the Lease if it is free, expired or already ours, or renews it.
// ok is false when another holder has it.
func (g *Guard) try(ctx context.Context) (ok bool, err error) {
	now := metav1.NewMicroTime(g.now())
	secs := int32(g.Duration / time.Second) //nolint:gosec // a few seconds
	l, err := g.Leases.Get(ctx, g.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		l = &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: g.Name}, Spec: coordinationv1.LeaseSpec{
			HolderIdentity: &g.Holder, LeaseDurationSeconds: &secs, AcquireTime: &now, RenewTime: &now}}
		g.annotate(l)
		if _, err = g.Leases.Create(ctx, l, metav1.CreateOptions{}); apierrors.IsAlreadyExists(err) {
			return false, nil
		}
		return err == nil, err
	}
	if err != nil {
		return false, err
	}
	s := &l.Spec
	mine := s.HolderIdentity != nil && *s.HolderIdentity == g.Holder
	free := s.HolderIdentity == nil || *s.HolderIdentity == ""
	expired := s.RenewTime == nil || s.LeaseDurationSeconds == nil ||
		g.now().After(s.RenewTime.Add(time.Duration(*s.LeaseDurationSeconds)*time.Second))
	if !mine && !free && !expired {
		return false, nil
	}
	if !mine {
		s.HolderIdentity, s.AcquireTime = &g.Holder, &now
		s.LeaseTransitions = ptr(derefInt(s.LeaseTransitions) + 1)
	}
	s.LeaseDurationSeconds, s.RenewTime = &secs, &now
	g.annotate(l)
	if _, err = g.Leases.Update(ctx, l, metav1.UpdateOptions{}); apierrors.IsConflict(err) {
		return false, nil // someone else wrote first
	}
	return err == nil, err
}

func (g *Guard) annotate(l *coordinationv1.Lease) {
	if g.Size == nil {
		return
	}
	if l.Annotations == nil {
		l.Annotations = map[string]string{}
	}
	l.Annotations[workload.AnnotationDBSize] = strconv.FormatInt(g.Size(), 10)
}

// release hands the Lease back at a clean stop, so the next pod need not
// wait for it to expire.
func (g *Guard) release(ctx context.Context) {
	l, err := g.Leases.Get(ctx, g.Name, metav1.GetOptions{})
	if err != nil || l.Spec.HolderIdentity == nil || *l.Spec.HolderIdentity != g.Holder {
		return
	}
	l.Spec.HolderIdentity = nil
	_, _ = g.Leases.Update(ctx, l, metav1.UpdateOptions{})
}

// Acquire blocks until the guard holds the Lease (or ctx ends).
func (g *Guard) Acquire(ctx context.Context) error {
	for {
		if ok, err := g.try(ctx); err == nil && ok {
			g.leader.Store(true)
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(g.Interval):
		}
	}
}

// Hold renews the Lease every Interval and returns ErrLost once another
// holder has it or renewals have failed for RenewDeadline; it returns nil
// when ctx ends.
func (g *Guard) Hold(ctx context.Context) error {
	last := g.now()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(g.Interval):
		}
		ok, err := g.try(ctx)
		switch {
		case err == nil && !ok:
			g.leader.Store(false)
			return ErrLost
		case err == nil:
			last = g.now()
		case g.now().Sub(last) >= g.RenewDeadline:
			g.leader.Store(false)
			return fmt.Errorf("%w: cannot renew: %w", ErrLost, err)
		}
	}
}

// Run takes the Lease, then runs child until it ends, ctx ends or the Lease
// is lost (child's context is cancelled). The Lease is handed back on a
// clean stop.
func (g *Guard) Run(ctx context.Context, child func(ctx context.Context, lost *atomic.Bool) error) error {
	if err := g.Acquire(ctx); err != nil {
		return err
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var lost atomic.Bool
	holdErr := make(chan error, 1)
	go func() {
		err := g.Hold(cctx)
		if err != nil {
			lost.Store(true)
			cancel()
		}
		holdErr <- err
	}()
	err := child(cctx, &lost)
	cancel()
	if herr := <-holdErr; herr != nil {
		return herr
	}
	g.leader.Store(false)
	g.release(context.WithoutCancel(ctx))
	return err
}

// Serve answers /leader: 200 while the guard holds the Lease. It is the
// sidecar's startup and readiness probe, so a pod that is not the holder
// never starts the app and never receives traffic.
func (g *Guard) Serve(ctx context.Context, addr string) error {
	mux := http.NewServeMux()
	mux.HandleFunc("/leader", func(w http.ResponseWriter, _ *http.Request) {
		if !g.Leader() {
			http.Error(w, "not the leader", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok"))
	})
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { <-ctx.Done(); _ = srv.Close() }()
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// Command runs argv as Run's child: SIGTERM at a clean stop (Litestream
// syncs and exits), SIGKILL when the Lease was lost (it must not write
// another byte to the replica).
func Command(argv []string) func(context.Context, *atomic.Bool) error {
	return func(ctx context.Context, lost *atomic.Bool) error {
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // the pod spec's own command
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		cmd.Cancel = func() error {
			if lost.Load() {
				return cmd.Process.Kill()
			}
			return cmd.Process.Signal(syscall.SIGTERM)
		}
		cmd.WaitDelay = 30 * time.Second
		err := cmd.Run()
		if ctx.Err() != nil && !lost.Load() {
			return nil // asked to stop
		}
		return err
	}
}

func ptr[T any](v T) *T { return &v }

func derefInt(p *int32) int32 {
	if p == nil {
		return 0
	}
	return *p
}
