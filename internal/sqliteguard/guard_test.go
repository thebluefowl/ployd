// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package sqliteguard

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/thebluefowl/ployd/internal/operator/workload"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func guards(t *testing.T) (a, b *Guard, cs *fake.Clientset, clk *clock) {
	t.Helper()
	cs = fake.NewClientset()
	clk = &clock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	mk := func(holder string) *Guard {
		return &Guard{Leases: cs.CoordinationV1().Leases("ns"), Name: "env-sqlite", Holder: holder, Duration: 15 * time.Second,
			RenewDeadline: 10 * time.Second, Interval: time.Millisecond, Now: clk.now, Size: func() int64 { return 42 }}
	}
	return mk("pod-0/a"), mk("pod-1/b"), cs, clk
}

// Two pods (a scale-up) never both hold the Lease; the second takes it only
// after the first stopped renewing for Duration.
func TestOnlyOneHolder(t *testing.T) {
	a, b, cs, clk := guards(t)
	ctx := context.Background()
	if ok, err := a.try(ctx); !ok || err != nil {
		t.Fatal("first pod takes a free Lease", ok, err)
	}
	if ok, _ := b.try(ctx); ok {
		t.Fatal("the second pod must not take a held Lease")
	}
	clk.add(14 * time.Second)
	if ok, _ := a.try(ctx); !ok {
		t.Fatal("the holder renews")
	}
	clk.add(14 * time.Second)
	if ok, _ := b.try(ctx); ok {
		t.Fatal("renewed 14 s ago: still held")
	}
	clk.add(2 * time.Second)
	if ok, _ := b.try(ctx); !ok {
		t.Fatal("expired: the second pod takes over")
	}
	if ok, _ := a.try(ctx); ok {
		t.Fatal("the old holder must not take it back")
	}
	l, _ := cs.CoordinationV1().Leases("ns").Get(ctx, "env-sqlite", metav1.GetOptions{})
	if *l.Spec.HolderIdentity != "pod-1/b" || *l.Spec.LeaseTransitions != 1 || l.Annotations[workload.AnnotationDBSize] != "42" {
		t.Fatalf("lease: %+v %v", l.Spec, l.Annotations)
	}
}

// Node partition: the holder cannot reach the API server; it stops
// replicating after RenewDeadline, before the Lease expires (Duration).
func TestPartitionedHolderStopsBeforeTakeover(t *testing.T) {
	a, _, cs, clk := guards(t)
	ctx := context.Background()
	var partitioned atomic.Bool
	cs.PrependReactor("*", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		if partitioned.Load() {
			return true, nil, errors.New("connection refused")
		}
		return false, nil, nil
	})
	started := make(chan struct{})
	var killed atomic.Bool
	done := make(chan error, 1)
	go func() {
		done <- a.Run(ctx, func(cctx context.Context, _ *atomic.Bool) error {
			close(started)
			<-cctx.Done()
			killed.Store(true)
			return nil
		})
	}()
	<-started
	partitioned.Store(true)
	// Time passes with every renewal failing.
	for i := 0; i < 20 && !killed.Load(); i++ {
		clk.add(time.Second)
		time.Sleep(5 * time.Millisecond)
		if clk.now().Sub(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) >= 15*time.Second {
			break
		}
	}
	if err := <-done; !errors.Is(err, ErrLost) {
		t.Fatalf("run: %v", err)
	}
	if !killed.Load() || a.Leader() {
		t.Fatal("the partitioned pod must stop and say so")
	}
	if got := clk.now().Sub(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)); got >= 15*time.Second {
		t.Fatalf("stopped only after %s: the Lease may have been taken over by then", got)
	}
}

// A clean stop hands the Lease back, so the next pod starts at once.
func TestCleanStopReleases(t *testing.T) {
	a, b, _, _ := guards(t)
	ctx, cancel := context.WithCancel(context.Background())
	running := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- a.Run(ctx, func(cctx context.Context, _ *atomic.Bool) error { close(running); <-cctx.Done(); return nil })
	}()
	<-running
	if !a.Leader() {
		t.Fatal("leader while running")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if ok, _ := b.try(context.Background()); !ok {
		t.Fatal("the next pod takes the released Lease immediately")
	}
}

// Losing the Lease to another holder stops the child at once.
func TestLeaseStolenStopsChild(t *testing.T) {
	a, _, cs, _ := guards(t)
	ctx := context.Background()
	running := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- a.Run(ctx, func(cctx context.Context, _ *atomic.Bool) error { close(running); <-cctx.Done(); return nil })
	}()
	<-running
	l, _ := cs.CoordinationV1().Leases("ns").Get(ctx, "env-sqlite", metav1.GetOptions{})
	other := "pod-9/z"
	l.Spec.HolderIdentity = &other
	if _, err := cs.CoordinationV1().Leases("ns").Update(ctx, l, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, ErrLost) {
		t.Fatalf("run: %v", err)
	}
}

func TestNotFoundIsCreated(t *testing.T) {
	a, _, cs, _ := guards(t)
	if _, err := cs.CoordinationV1().Leases("ns").Get(context.Background(), "env-sqlite", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	if ok, err := a.try(context.Background()); !ok || err != nil {
		t.Fatal(ok, err)
	}
}
