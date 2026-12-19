// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package logs keeps each running build's log in memory for live readers
// (GET /builds/{id}/logs?follow=1) and redacts build-time secret values
// before anything is stored or served.
package logs

import (
	"bytes"
	"context"
	"io"
	"sort"
	"sync"
)

// MaxBytes caps one build's log; past it the log is cut and says so.
const MaxBytes = 16 << 20

// Truncated is appended once when a log reaches MaxBytes.
const Truncated = "\n[ployd] log truncated: over 16 MiB\n"

// Buffer is one build's log: appended by the scheduler, read by any number
// of followers.
type Buffer struct {
	mu      sync.Mutex
	data    []byte
	closed  bool
	cut     bool
	changed chan struct{} // closed and replaced on every write
	redact  *Redactor
}

// NewBuffer returns an open buffer that redacts with r (may be nil).
func NewBuffer(r *Redactor) *Buffer {
	return &Buffer{changed: make(chan struct{}), redact: r}
}

// Write appends p (redacted). Writes after Close are dropped.
func (b *Buffer) Write(p []byte) (int, error) {
	n := len(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.redact != nil {
		p = b.redact.Redact(p)
	}
	if b.closed {
		return n, nil
	}
	if !b.cut {
		if len(b.data)+len(p) > MaxBytes {
			p = p[:max(0, MaxBytes-len(b.data))]
			b.data = append(b.data, p...)
			b.data = append(b.data, Truncated...)
			b.cut = true
		} else {
			b.data = append(b.data, p...)
		}
	}
	close(b.changed)
	b.changed = make(chan struct{})
	return n, nil
}

// SetRedactor changes the redactor for later writes (the scheduler learns
// a build's secrets after its first log lines).
func (b *Buffer) SetRedactor(r *Redactor) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.redact = r
}

// Redact masks the buffer's secret values in s.
func (b *Buffer) Redact(s string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.redact.RedactString(s)
}

// Close marks the log complete; followers return once they have read it.
func (b *Buffer) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.closed {
		b.closed = true
		close(b.changed)
	}
}

// Bytes returns a copy of the log so far.
func (b *Buffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Clone(b.data)
}

// Closed reports whether the log is complete.
func (b *Buffer) Closed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed
}

// Follow writes the log from the start to w, then (when follow is true)
// every new write until the log closes or ctx ends. flush is called after
// each write (may be nil).
func (b *Buffer) Follow(ctx context.Context, w io.Writer, follow bool, flush func()) error {
	off := 0
	for {
		b.mu.Lock()
		chunk := bytes.Clone(b.data[off:])
		closed, wait := b.closed, b.changed
		b.mu.Unlock()
		if len(chunk) > 0 {
			if _, err := w.Write(chunk); err != nil {
				return err
			}
			off += len(chunk)
			if flush != nil {
				flush()
			}
		}
		if closed || !follow {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wait:
		}
	}
}

// Hub holds the buffers of the builds this replica runs.
type Hub struct {
	mu   sync.Mutex
	bufs map[string]*Buffer
}

// NewHub returns an empty hub.
func NewHub() *Hub { return &Hub{bufs: map[string]*Buffer{}} }

// Open returns build id's buffer, creating it with r when missing.
func (h *Hub) Open(id string, r *Redactor) *Buffer {
	h.mu.Lock()
	defer h.mu.Unlock()
	if b, ok := h.bufs[id]; ok {
		return b
	}
	b := NewBuffer(r)
	h.bufs[id] = b
	return b
}

// Get returns build id's buffer.
func (h *Hub) Get(id string) (*Buffer, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	b, ok := h.bufs[id]
	return b, ok
}

// Drop forgets build id's buffer (after it was persisted).
func (h *Hub) Drop(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.bufs, id)
}

// Mask replaces a secret value in logs.
const Mask = "********"

// MinSecretLen is the shortest value redacted: shorter ones ("1", "true")
// would mask ordinary output and leak almost nothing.
const MinSecretLen = 4

// Redactor replaces secret values in log output.
type Redactor struct {
	values [][]byte
}

// NewRedactor redacts each of values (longest first, so a value that
// contains another is masked whole).
func NewRedactor(values ...string) *Redactor {
	var vs [][]byte
	seen := map[string]bool{}
	for _, v := range values {
		if len(v) < MinSecretLen || seen[v] {
			continue
		}
		seen[v] = true
		vs = append(vs, []byte(v))
	}
	sort.Slice(vs, func(i, j int) bool { return len(vs[i]) > len(vs[j]) })
	return &Redactor{values: vs}
}

// Redact returns p with every secret value masked.
func (r *Redactor) Redact(p []byte) []byte {
	if r == nil || len(r.values) == 0 {
		return p
	}
	out := p
	for _, v := range r.values {
		if bytes.Contains(out, v) {
			out = bytes.ReplaceAll(out, v, []byte(Mask))
		}
	}
	return out
}

// RedactString is Redact for a string.
func (r *Redactor) RedactString(s string) string { return string(r.Redact([]byte(s))) }

// Writer redacts every Write before passing it to W. A secret split across
// two writes is caught by redacting whole lines: Writer buffers until a
// newline (or Flush).
type Writer struct {
	W       io.Writer
	R       *Redactor
	mu      sync.Mutex
	pending []byte
}

// Write buffers p and forwards every complete line, redacted.
func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pending = append(w.pending, p...)
	i := bytes.LastIndexByte(w.pending, '\n')
	if i < 0 {
		if len(w.pending) < 64<<10 {
			return len(p), nil
		}
		i = len(w.pending) - 1
	}
	line := w.pending[:i+1]
	if _, err := w.W.Write(w.R.Redact(line)); err != nil {
		return 0, err
	}
	w.pending = append(w.pending[:0], w.pending[i+1:]...)
	return len(p), nil
}

// Flush forwards what is left.
func (w *Writer) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.pending) == 0 {
		return nil
	}
	_, err := w.W.Write(w.R.Redact(w.pending))
	w.pending = w.pending[:0]
	return err
}
