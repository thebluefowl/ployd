// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zeebo/blake3"

	"github.com/thebluefowl/ployd/internal/build/objstore"
)

// Store is the slice of object storage the edge reads: whole objects by key.
// objstore.S3 is the production implementation; it returns
// objstore.ErrNotFound for a missing key.
type Store interface {
	Get(ctx context.Context, key string) ([]byte, error)
}

// ErrInvalid marks a key, hash or document the edge refuses to use.
var ErrInvalid = errors.New("invalid")

// Content reads manifests and blobs from object storage, with an in-memory
// LRU and a local disk cache. Both are content-addressed (a manifest key
// names one release, a blob key its BLAKE3 hash), so nothing cached here
// ever goes stale; the caches only need bounding.
type Content struct {
	store   Store
	metrics *Metrics

	mu        sync.Mutex // guards the three below
	manifests *lru[*Manifest]
	blobs     *lru[[]byte]
	flights   map[string]*flight

	// writes tracks background disk-cache writes, so Wait can drain them.
	writes sync.WaitGroup

	// disk is <state>/cache, holding blobs/ and manifests/; "" when no state
	// dir is set.
	disk string
}

// flight is one in-progress fetch; others wanting the same key wait on it.
type flight struct{ done chan struct{} }

// NewContent returns a Content caching up to memoryBytes of blobs in memory
// and, when stateDir is not empty, on disk under stateDir/cache.
func NewContent(store Store, stateDir string, memoryBytes int, m *Metrics) *Content {
	c := &Content{
		store:     store,
		metrics:   m,
		manifests: newLRU[*Manifest](1024),
		blobs:     newLRU[[]byte](memoryBytes),
		flights:   map[string]*flight{},
	}
	if stateDir != "" {
		c.disk = filepath.Join(stateDir, "cache")
		for _, sub := range []string{"blobs", "manifests"} {
			if err := os.MkdirAll(filepath.Join(c.disk, sub), 0o750); err != nil {
				log.Printf("disk cache %s: %v", c.disk, err)
			}
		}
	}
	return c
}

// ValidHash reports whether h is a lowercase 64-digit hex BLAKE3 hash.
func ValidHash(h string) bool {
	if len(h) != 64 {
		return false
	}
	for i := 0; i < len(h); i++ {
		if c := h[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// ValidKey reports whether k is made only of characters object keys use, so
// a key from the route map can never step out of the cache directory.
func ValidKey(k string) bool {
	if k == "" || strings.Contains(k, "..") || k[0] == '/' {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '_' || c == '-' || c == '.' || c == '/'
		if !ok {
			return false
		}
	}
	return true
}

func blobHash(b []byte) string {
	sum := blake3.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// once runs fn for key unless one is already running, in which case it
// waits for that one to end and then looks in the cache (check) before
// trying itself, as the Rust edge's per-key gate does: waiters of a fetch
// that failed retry one after another, they do not share its error.
func once[T any](c *Content, key string, check func() (T, bool), fn func() (T, error)) (T, error) {
	for {
		c.mu.Lock()
		if f, ok := c.flights[key]; ok {
			c.mu.Unlock()
			<-f.done
			if v, ok := check(); ok {
				return v, nil
			}
			continue
		}
		f := &flight{done: make(chan struct{})}
		c.flights[key] = f
		c.mu.Unlock()
		defer func() {
			c.mu.Lock()
			delete(c.flights, key)
			c.mu.Unlock()
			close(f.done)
		}()
		return fn()
	}
}

// Manifest returns the parsed manifest stored under key.
func (c *Content) Manifest(ctx context.Context, key string) (*Manifest, error) {
	if m, ok := c.cachedManifest(key); ok {
		return m, nil
	}
	if !ValidKey(key) {
		return nil, fmt.Errorf("%w: manifest key %q", ErrInvalid, key)
	}
	ctx = context.WithoutCancel(ctx)
	return once(c, key, func() (*Manifest, bool) { return c.cachedManifest(key) },
		func() (*Manifest, error) { return c.loadManifest(ctx, key) })
}

func (c *Content) cachedManifest(key string) (*Manifest, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.manifests.get(key)
}

func (c *Content) loadManifest(ctx context.Context, key string) (*Manifest, error) {
	if m, ok := c.cachedManifest(key); ok {
		return m, nil
	}
	var path string
	var b []byte
	if c.disk != "" {
		path = filepath.Join(c.disk, "manifests", strings.ReplaceAll(key, "/", "_"))
		b, _ = os.ReadFile(path) //nolint:gosec // key passed ValidKey
	}
	fromStore := b == nil
	if fromStore {
		var err error
		if b, err = c.get(ctx, key); err != nil {
			return nil, err
		}
	}
	m, err := ParseManifest(b)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if fromStore && path != "" {
		c.writeAsync(path, b)
	}
	c.mu.Lock()
	c.manifests.insert(key, m, 1)
	c.mu.Unlock()
	return m, nil
}

// ForgetManifest drops a cached manifest (Invalidate). Disk copies stay: a
// manifest key names one release and its bytes never change.
func (c *Content) ForgetManifest(key string) {
	c.mu.Lock()
	c.manifests.remove(key)
	c.mu.Unlock()
}

// Blob returns the bytes of blobs/<hash>, checked against the hash. The
// slice is shared with the cache: callers must not modify it.
func (c *Content) Blob(ctx context.Context, hash string) ([]byte, error) {
	if b, ok := c.cachedBlob(hash); ok {
		return b, nil
	}
	if !ValidHash(hash) {
		return nil, fmt.Errorf("%w: blob hash %q", ErrInvalid, hash)
	}
	ctx = context.WithoutCancel(ctx)
	return once(c, hash, func() ([]byte, bool) { return c.cachedBlob(hash) },
		func() ([]byte, error) { return c.loadBlob(ctx, hash) })
}

func (c *Content) cachedBlob(hash string) ([]byte, bool) {
	c.mu.Lock()
	b, ok := c.blobs.get(hash)
	c.mu.Unlock()
	if ok {
		c.metrics.cacheMemory.Inc()
	}
	return b, ok
}

func (c *Content) loadBlob(ctx context.Context, hash string) ([]byte, error) {
	if b, ok := c.cachedBlob(hash); ok {
		return b, nil
	}
	var path string
	if c.disk != "" {
		path = filepath.Join(c.disk, "blobs", hash)
		if b, err := os.ReadFile(path); err == nil { //nolint:gosec // hash passed ValidHash
			if blobHash(b) == hash {
				c.metrics.cacheDisk.Inc()
				c.remember(hash, b)
				return b, nil
			}
			_ = os.Remove(path)
		}
	}
	b, err := c.get(ctx, "blobs/"+hash)
	if err != nil {
		return nil, err
	}
	if blobHash(b) != hash {
		return nil, fmt.Errorf("%w: blob %s does not match its hash", ErrInvalid, hash)
	}
	c.metrics.cacheStore.Inc()
	if path != "" {
		c.writeAsync(path, b)
	}
	c.remember(hash, b)
	return b, nil
}

func (c *Content) remember(hash string, b []byte) {
	c.mu.Lock()
	c.blobs.insert(hash, b, len(b))
	c.mu.Unlock()
}

func (c *Content) get(ctx context.Context, key string) ([]byte, error) {
	b, err := c.store.Get(ctx, key)
	if err != nil {
		if errors.Is(err, objstore.ErrNotFound) {
			return nil, fmt.Errorf("%s: %w", key, objstore.ErrNotFound)
		}
		c.metrics.storeErrors.Inc()
		return nil, fmt.Errorf("object store: %w", err)
	}
	return b, nil
}

// TrimDisk keeps the disk cache under maxBytes by removing the files
// modified longest ago (a hit does not touch them, so this is closer to
// FIFO, which is fine for immutable blobs).
func (c *Content) TrimDisk(maxBytes int64) {
	if c.disk == "" {
		return
	}
	type file struct {
		mod  time.Time
		size int64
		path string
	}
	var files []file
	var total int64
	for _, sub := range []string{"blobs", "manifests"} {
		entries, err := os.ReadDir(filepath.Join(c.disk, sub))
		if err != nil {
			continue
		}
		for _, e := range entries {
			if info, err := e.Info(); err == nil && info.Mode().IsRegular() {
				files = append(files, file{info.ModTime(), info.Size(), filepath.Join(c.disk, sub, e.Name())})
				total += info.Size()
			}
		}
	}
	if total <= maxBytes {
		return
	}
	slices.SortFunc(files, func(a, b file) int {
		if d := a.mod.Compare(b.mod); d != 0 {
			return d
		}
		return strings.Compare(a.path, b.path)
	})
	for _, f := range files {
		if total <= maxBytes {
			break
		}
		if os.Remove(f.path) == nil {
			total -= f.size
		}
	}
}

// writeAsync writes the cache file in the background.
func (c *Content) writeAsync(path string, b []byte) {
	c.writes.Go(func() { writeAtomic(path, b) })
}

// Wait blocks until background disk-cache writes have finished.
func (c *Content) Wait() { c.writes.Wait() }

var tmpSeq atomic.Uint64

// writeAtomic writes b to path through a temporary file and a rename; a
// failure only costs a later cache miss.
func writeAtomic(path string, b []byte) {
	tmp := fmt.Sprintf("%s.tmp.%d.%d", path, os.Getpid(), tmpSeq.Add(1))
	if err := os.WriteFile(tmp, b, 0o600); err != nil { //nolint:gosec // path is the cache dir plus a validated key
		_ = os.Remove(tmp)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
	}
}

// BlobHash is the hex BLAKE3 hash blobs are stored and named by.
func BlobHash(b []byte) string { return blobHash(b) }
