// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package envelope

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func key(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, KeySize)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	return k
}

func TestSealOpenRoundTrip(t *testing.T) {
	ctx := context.Background()
	ks, err := NewStaticKeys("k1", map[string][]byte{"k1": key(t)})
	if err != nil {
		t.Fatal(err)
	}
	e := NewLocal(ks)
	pt := []byte("postgres://user:hunter2@db/app")
	s1, err := e.Seal(ctx, pt, []byte("aad"))
	if err != nil {
		t.Fatal(err)
	}
	s2, _ := e.Seal(ctx, pt, []byte("aad"))
	if bytes.Equal(s1, s2) {
		t.Fatal("two seals of one value are equal: data key or nonce reused")
	}
	if bytes.Contains(s1, pt) || bytes.Contains(s1, []byte("hunter2")) {
		t.Fatal("plaintext visible in sealed value")
	}
	got, err := e.Open(ctx, s1, []byte("aad"))
	if err != nil || !bytes.Equal(got, pt) {
		t.Fatalf("open = %q, %v", got, err)
	}
	if _, err := e.Open(ctx, s1, []byte("other")); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("wrong aad: %v", err)
	}
	bad := append([]byte(nil), s1...)
	bad[len(bad)-1] ^= 1
	if _, err := e.Open(ctx, bad, []byte("aad")); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("tampered: %v", err)
	}
	if _, err := e.Open(ctx, []byte{9, 9}, nil); !errors.Is(err, ErrMalformed) {
		t.Fatalf("malformed: %v", err)
	}
	if id, _ := KeyID(s1); id != "k1" {
		t.Fatalf("KeyID = %q", id)
	}
}

func TestRotation(t *testing.T) {
	ctx := context.Background()
	k1, k2 := key(t), key(t)
	old, _ := NewStaticKeys("k1", map[string][]byte{"k1": k1})
	sealed, err := NewLocal(old).Seal(ctx, []byte("secret"), nil)
	if err != nil {
		t.Fatal(err)
	}
	both, _ := NewStaticKeys("k2", map[string][]byte{"k1": k1, "k2": k2})
	e := NewLocal(both)
	if got, err := e.Open(ctx, sealed, nil); err != nil || string(got) != "secret" {
		t.Fatalf("old value under new key set: %q %v", got, err)
	}
	re, err := e.Rewrap(ctx, sealed)
	if err != nil {
		t.Fatal(err)
	}
	if id, _ := KeyID(re); id != "k2" {
		t.Fatalf("rewrapped key id %q", id)
	}
	onlyNew, _ := NewStaticKeys("k2", map[string][]byte{"k2": k2})
	if got, err := NewLocal(onlyNew).Open(ctx, re, nil); err != nil || string(got) != "secret" {
		t.Fatalf("rewrapped value: %q %v", got, err)
	}
	if _, err := NewLocal(onlyNew).Open(ctx, sealed, nil); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("retired key: %v", err)
	}
}

func TestKeySources(t *testing.T) {
	k1, k2 := key(t), key(t)
	dir := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(dir, "k2026-01"), []byte(base64.StdEncoding.EncodeToString(k1)+"\n"), 0o600))
	must(os.WriteFile(filepath.Join(dir, "k2026-12"), []byte(base64.StdEncoding.EncodeToString(k2)), 0o600))
	must(os.Mkdir(filepath.Join(dir, "..data"), 0o700))
	ks, err := KeysFromDir(dir)
	must(err)
	if id, _, _ := ks.Current(context.Background()); id != "k2026-12" {
		t.Fatalf("default current = %q", id)
	}
	must(os.WriteFile(filepath.Join(dir, "current"), []byte("k2026-01\n"), 0o600))
	ks, err = KeysFromDir(dir)
	must(err)
	if id, k, _ := ks.Current(context.Background()); id != "k2026-01" || !bytes.Equal(k, k1) {
		t.Fatalf("current file ignored: %q", id)
	}

	t.Setenv("PLOYD_TEST_KEYS", "a:"+base64.StdEncoding.EncodeToString(k1)+",b:"+base64.StdEncoding.EncodeToString(k2))
	ks, err = KeysFromEnv("PLOYD_TEST_KEYS")
	must(err)
	if id, _, _ := ks.Current(context.Background()); id != "a" {
		t.Fatalf("env current = %q", id)
	}
	if _, err := ParseKeys("a:" + base64.StdEncoding.EncodeToString([]byte("short"))); err == nil {
		t.Fatal("short key accepted")
	}
	if _, err := NewStaticKeys("x", map[string][]byte{"y": k1}); err == nil {
		t.Fatal("missing current accepted")
	}
}

func TestKMSStub(t *testing.T) {
	e := New(&KMSWrapper{KeyID: "alias/ployd"})
	if _, err := e.Seal(context.Background(), []byte("x"), nil); !errors.Is(err, ErrKMSNotImplemented) {
		t.Fatalf("stub: %v", err)
	}
}
