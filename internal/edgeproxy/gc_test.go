// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

const hour = int64(3600)

func gcAt(now int64) GCOptions {
	o := DefaultGCOptions()
	o.Now, o.Holder = now, "test"
	return o
}

func TestGCSweepsOnlyAfterTwoRunsAGracePeriodApart(t *testing.T) {
	ctx := context.Background()
	s := newStore()
	s.release(rel("live"), files{"/index.html": "live", "/assets/a.js": "a"}, nil, nil)
	live := blobHash([]byte("live"))
	orphan := s.putBlob([]byte("orphan"))
	later := s.putBlob([]byte("referenced later"))
	s.put("encodings/"+orphan+".json", []byte("[]"))
	// Pretend the blobs are two days old.
	t0 := time.Now().Unix() + 48*hour

	r, err := RunGC(ctx, s, gcAt(t0))
	if err != nil {
		t.Fatal(err)
	}
	mustEq(t, "manifests", r.Manifests, 1)
	mustEq(t, "blobs", r.Blobs, 4)
	mustEq(t, "new candidates", r.NewCandidates, 2)
	mustEq(t, "first sighting never deletes", len(r.Deleted), 0)

	// A deploy that skipped the existing blob writes its manifest now.
	s.release(rel("new"), files{"/x.js": "referenced later"}, nil, map[string]any{"fallback": nil})

	r, err = RunGC(ctx, s, gcAt(t0+hour))
	if err != nil {
		t.Fatal(err)
	}
	mustEq(t, "inside the grace period", len(r.Deleted), 0)

	r, err = RunGC(ctx, s, gcAt(t0+25*hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Deleted) != 1 || r.Deleted[0] != orphan {
		t.Fatalf("deleted %v, want [%s]", r.Deleted, orphan)
	}
	mustEq(t, "orphan blob gone", s.has("blobs/"+orphan), false)
	mustEq(t, "its encodings gone", s.has("encodings/"+orphan+".json"), false)
	mustEq(t, "live blob kept", s.has("blobs/"+live), true)
	mustEq(t, "later-referenced blob kept", s.has("blobs/"+later), true)
	mustEq(t, "the lock is released", s.has(GCLockKey), false)
}

func TestAFreshlyUploadedBlobIsNeverSwept(t *testing.T) {
	s := newStore()
	young := s.putBlob([]byte("just uploaded"))
	// gc saw this hash unreferenced long ago (an earlier, deleted upload).
	state, _ := json.Marshal(map[string]any{"candidates": map[string]int64{young: time.Now().Unix() - 72*hour}})
	s.put(GCStateKey, state)
	r, err := RunGC(context.Background(), s, gcAt(time.Now().Unix()))
	if err != nil {
		t.Fatal(err)
	}
	mustEq(t, "deleted", len(r.Deleted), 0)
	mustEq(t, "kept", s.has("blobs/"+young), true)
}

func gcStateWith(hash string, first int64) []byte {
	b, _ := json.Marshal(map[string]any{"candidates": map[string]int64{hash: first}})
	return b
}

func TestAnUnreadableManifestStopsTheSweep(t *testing.T) {
	s := newStore()
	orphan := s.putBlob([]byte("orphan"))
	s.put(GCStateKey, gcStateWith(orphan, 0))
	s.put("manifests/rel_broken.json", []byte("{not json"))
	if _, err := RunGC(context.Background(), s, gcAt(time.Now().Unix()+48*hour)); err == nil {
		t.Error("an unreadable manifest did not stop the sweep")
	}
	mustEq(t, "orphan kept", s.has("blobs/"+orphan), true)
}

func TestGCSingleWriterLockAndDryRun(t *testing.T) {
	ctx := context.Background()
	s := newStore()
	orphan := s.putBlob([]byte("orphan"))
	s.put(GCStateKey, gcStateWith(orphan, 0))
	now := time.Now().Unix() + 48*hour
	lock, _ := json.Marshal(gcLock{Holder: "other", Expires: now + hour})
	s.put(GCLockKey, lock)
	if _, err := RunGC(ctx, s, gcAt(now)); err == nil || !strings.Contains(err.Error(), "another gc") {
		t.Fatalf("held lock: %v", err)
	}

	// A dry run reports without the lock and deletes nothing.
	o := gcAt(now)
	o.DryRun = true
	r, err := RunGC(ctx, s, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Deleted) != 1 || r.Deleted[0] != orphan || !r.DryRun {
		t.Fatalf("dry run: %+v", r)
	}
	mustEq(t, "dry run keeps the blob", s.has("blobs/"+orphan), true)

	// An expired lock is taken over.
	r, err = RunGC(ctx, s, gcAt(now+2*hour))
	if err != nil {
		t.Fatal(err)
	}
	mustEq(t, "deleted", len(r.Deleted), 1)
	mustEq(t, "blob gone", s.has("blobs/"+orphan), false)
}

func TestGCWithoutConditionalPutRunsAnyway(t *testing.T) {
	s := newStore()
	s.noConditional = true
	orphan := s.putBlob([]byte("orphan"))
	s.put(GCStateKey, gcStateWith(orphan, 0))
	r, err := RunGC(context.Background(), s, gcAt(time.Now().Unix()+48*hour))
	if err != nil {
		t.Fatal(err)
	}
	mustEq(t, "deleted", len(r.Deleted), 1)
}

func TestGCReportJSONShape(t *testing.T) {
	r, err := RunGC(context.Background(), newStore(), gcAt(time.Now().Unix()))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(r)
	mustEq(t, "report", string(b), `{"manifests":0,"marked":0,"blobs":0,"newCandidates":0,"deleted":[],"dryRun":false}`)
}
