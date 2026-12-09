// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package logs_test

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/thebluefowl/ployd/internal/build/logs"
)

func TestRedactor(t *testing.T) {
	r := logs.NewRedactor("hunter2-long", "hunter2", "ab", "")
	got := string(r.Redact([]byte("pw=hunter2-long and hunter2 and ab")))
	if got != "pw="+logs.Mask+" and "+logs.Mask+" and ab" {
		t.Fatalf("got %q", got)
	}
}

func TestWriterRedactsAcrossWrites(t *testing.T) {
	var out bytes.Buffer
	w := &logs.Writer{W: &out, R: logs.NewRedactor("supersecret")}
	_, _ = w.Write([]byte("token=super"))
	_, _ = w.Write([]byte("secret\nnext "))
	_ = w.Flush()
	if strings.Contains(out.String(), "supersecret") || out.String() != "token="+logs.Mask+"\nnext " {
		t.Fatalf("out = %q", out.String())
	}
}

func TestBufferFollow(t *testing.T) {
	b := logs.NewBuffer(nil)
	_, _ = b.Write([]byte("one\n"))
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- b.Follow(context.Background(), &out, true, nil) }()
	time.Sleep(20 * time.Millisecond)
	b.SetRedactor(logs.NewRedactor("s3cret"))
	_, _ = b.Write([]byte("two s3cret\n"))
	b.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("follow did not end on close")
	}
	if out.String() != "one\ntwo "+logs.Mask+"\n" {
		t.Fatalf("out = %q", out.String())
	}
	// Not following returns what is there.
	var snap bytes.Buffer
	_ = b.Follow(context.Background(), &snap, false, nil)
	if snap.String() != out.String() {
		t.Fatal("snapshot differs")
	}
}

func TestBufferCap(t *testing.T) {
	b := logs.NewBuffer(nil)
	chunk := bytes.Repeat([]byte("x"), 1<<20)
	for range 20 {
		_, _ = b.Write(chunk)
	}
	if n := len(b.Bytes()); n != logs.MaxBytes+len(logs.Truncated) {
		t.Fatalf("len = %d", n)
	}
}
