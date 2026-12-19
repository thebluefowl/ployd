// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/thebluefowl/ployd/internal/build/objstore"
)

// `ployd-edge gc`: mark-and-sweep of blobs/ with a grace period.
//
// Mark: every blob named by any manifest under manifests/ (a manifest that
// cannot be read stops the run: sweeping without it could delete live
// blobs). Sweep: a blob nobody names is deleted only when it has been
// unreferenced on two runs at least grace (default 24 h) apart AND its
// object is older than grace. The first sighting is kept in gc/state.json.
// This is what makes the race safe: ployd-sync skips a blob that already
// exists and writes its manifest minutes later; a blob it relied on is
// either already marked or still a candidate younger than the grace period
// when the manifest lands, and the next run marks it.
//
// Single writer. Run it as ONE CronJob (concurrencyPolicy: Forbid), never
// from the serving replicas. As a second line, the run takes gc/lock with a
// create-only PUT (If-None-Match: *) and refuses to start while another
// unexpired lock exists; on a store that does not support conditional PUTs
// it warns and relies on the CronJob alone.

const (
	// GCStateKey holds the candidates of the previous runs.
	GCStateKey = "gc/state.json"
	// GCLockKey is the single-writer lock.
	GCLockKey = "gc/lock"
	// DefaultGCGrace is the default grace period.
	DefaultGCGrace = 24 * time.Hour
	gcLockTTL      = 3600
)

// GCStore is what gc needs of object storage; objstore.S3 satisfies it.
type GCStore interface {
	Store
	Put(ctx context.Context, key string, body []byte, contentType string) error
	PutIfAbsent(ctx context.Context, key string, body []byte, contentType string) error
	List(ctx context.Context, prefix string) ([]objstore.Object, error)
	Delete(ctx context.Context, key string) error
}

// GCOptions tunes a run.
type GCOptions struct {
	Grace  time.Duration
	DryRun bool
	// Now is the clock in unix seconds (tests set it).
	Now    int64
	Holder string
}

// DefaultGCOptions are a 24 h grace period, the real clock and this pod as
// the lock holder.
func DefaultGCOptions() GCOptions {
	holder := os.Getenv("HOSTNAME")
	if holder == "" {
		holder = "ployd-edge-gc"
	}
	return GCOptions{Grace: DefaultGCGrace, Now: time.Now().Unix(), Holder: holder}
}

// GCReport is what a run prints.
type GCReport struct {
	Manifests     int      `json:"manifests"`
	Marked        int      `json:"marked"`
	Blobs         int      `json:"blobs"`
	NewCandidates int      `json:"newCandidates"`
	Deleted       []string `json:"deleted"`
	DryRun        bool     `json:"dryRun"`
}

type gcState struct {
	// Candidates maps a blob hash to the unix seconds it was first seen
	// unreferenced.
	Candidates map[string]int64 `json:"candidates"`
}

type gcLock struct {
	Holder  string `json:"holder"`
	Expires int64  `json:"expires"`
}

func getOpt(ctx context.Context, s GCStore, key string) ([]byte, error) {
	b, err := s.Get(ctx, key)
	if errors.Is(err, objstore.ErrNotFound) {
		return nil, nil
	}
	return b, err
}

// lock takes gc/lock; held is whether this run now holds it.
func gcTakeLock(ctx context.Context, s GCStore, o GCOptions) (held bool, err error) {
	body, _ := json.Marshal(gcLock{Holder: o.Holder, Expires: o.Now + gcLockTTL})
	switch err := s.PutIfAbsent(ctx, GCLockKey, body, "application/json"); {
	case err == nil:
		return true, nil
	case errors.Is(err, objstore.ErrExists):
		var l gcLock
		if b, err := getOpt(ctx, s, GCLockKey); err != nil {
			return false, err
		} else if json.Unmarshal(b, &l) == nil && l.Expires > o.Now {
			return false, fmt.Errorf("another gc holds %s (%s) until %d", GCLockKey, l.Holder, l.Expires)
		}
		return true, s.Put(ctx, GCLockKey, body, "application/json")
	case errors.Is(err, objstore.ErrNoConditionalPut):
		log.Printf("gc: the store has no conditional PUT; relying on a single CronJob")
		return false, nil
	default:
		return false, err
	}
}

// RunGC runs one mark-and-sweep.
func RunGC(ctx context.Context, s GCStore, o GCOptions) (*GCReport, error) {
	held := false
	if !o.DryRun {
		var err error
		if held, err = gcTakeLock(ctx, s, o); err != nil {
			return nil, err
		}
	}
	rep, err := gcSweep(ctx, s, o)
	if held {
		_ = s.Delete(ctx, GCLockKey)
	}
	return rep, err
}

// gcMark is every blob hash named by any manifest, and how many manifests
// there are.
func gcMark(ctx context.Context, s GCStore) (map[string]bool, int, error) {
	marked := map[string]bool{}
	count := 0
	objs, err := s.List(ctx, "manifests/")
	if err != nil {
		return nil, 0, fmt.Errorf("listing manifests/: %w", err)
	}
	for _, o := range objs {
		if !strings.HasSuffix(o.Key, ".json") {
			continue
		}
		b, err := s.Get(ctx, o.Key)
		if err != nil {
			return nil, 0, fmt.Errorf("reading %s: %w", o.Key, err)
		}
		m, err := ParseManifest(b)
		if err != nil {
			return nil, 0, fmt.Errorf("%s is not a readable manifest (%w); not sweeping", o.Key, err)
		}
		for _, f := range m.Files {
			marked[f.Hash] = true
			for _, e := range f.Encodings {
				marked[e.Hash] = true
			}
		}
		count++
	}
	return marked, count, nil
}

func gcSweep(ctx context.Context, s GCStore, o GCOptions) (*GCReport, error) {
	grace := int64(o.Grace / time.Second)
	rep := &GCReport{DryRun: o.DryRun, Deleted: []string{}}
	marked, manifests, err := gcMark(ctx, s)
	if err != nil {
		return nil, err
	}
	rep.Manifests, rep.Marked = manifests, len(marked)

	var state gcState
	if b, err := getOpt(ctx, s, GCStateKey); err != nil {
		return nil, err
	} else if b != nil {
		if err := json.Unmarshal(b, &state); err != nil {
			return nil, fmt.Errorf("reading gc/state.json: %w", err)
		}
	}
	if state.Candidates == nil {
		state.Candidates = map[string]int64{}
	}
	blobs, err := s.List(ctx, "blobs/")
	if err != nil {
		return nil, fmt.Errorf("listing blobs/: %w", err)
	}
	seen := map[string]bool{}
	var doomed []string
	for _, b := range blobs {
		hash := b.Key[strings.LastIndexByte(b.Key, '/')+1:]
		if !ValidHash(hash) {
			continue
		}
		rep.Blobs++
		seen[hash] = true
		if marked[hash] {
			delete(state.Candidates, hash)
			continue
		}
		young := b.Modified.Unix() > o.Now-grace
		if first, ok := state.Candidates[hash]; !ok {
			state.Candidates[hash] = o.Now
			rep.NewCandidates++
		} else if o.Now-first >= grace && !young {
			doomed = append(doomed, hash)
		}
	}
	// A manifest may have landed since the mark: ployd-sync skips a blob
	// that exists. Mark again right before deleting and spare what it names.
	if !o.DryRun && len(doomed) > 0 {
		again, _, err := gcMark(ctx, s)
		if err != nil {
			return nil, err
		}
		doomed = slices.DeleteFunc(doomed, func(h string) bool { return again[h] })
	}
	for _, hash := range doomed {
		if !o.DryRun {
			if err := s.Delete(ctx, "blobs/"+hash); err != nil {
				return nil, err
			}
			if err := s.Delete(ctx, "encodings/"+hash+".json"); err != nil {
				return nil, err
			}
			delete(state.Candidates, hash)
		}
		rep.Deleted = append(rep.Deleted, hash)
	}
	for h := range state.Candidates {
		if !seen[h] {
			delete(state.Candidates, h)
		}
	}
	if !o.DryRun {
		b, _ := json.Marshal(state)
		if err := s.Put(ctx, GCStateKey, b, "application/json"); err != nil {
			return nil, fmt.Errorf("writing gc/state.json: %w", err)
		}
	}
	slices.Sort(rep.Deleted)
	return rep, nil
}
