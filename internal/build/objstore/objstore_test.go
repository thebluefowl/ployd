// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package objstore_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/thebluefowl/ployd/internal/build/objstore"
)

func roundTrip(t *testing.T, s objstore.Store, key string) {
	t.Helper()
	ctx := context.Background()
	if ok, err := s.Exists(ctx, key); err != nil || ok {
		t.Fatalf("exists before put: %v %v", ok, err)
	}
	if _, err := s.Get(ctx, key); !errors.Is(err, objstore.ErrNotFound) {
		t.Fatalf("get missing: %v", err)
	}
	if err := s.Put(ctx, key, []byte("hello\n"), "text/plain"); err != nil {
		t.Fatal(err)
	}
	b, err := s.Get(ctx, key)
	if err != nil || string(b) != "hello\n" {
		t.Fatalf("get: %q %v", b, err)
	}
	if ok, err := s.Exists(ctx, key); err != nil || !ok {
		t.Fatalf("exists after put: %v %v", ok, err)
	}
}

func TestMemory(t *testing.T) { roundTrip(t, objstore.NewMemory(), "logs/bld_x.txt") }

// Against a real S3-compatible store (CI's SeaweedFS) when
// PLOYD_TEST_S3_ENDPOINT is set.
func TestS3(t *testing.T) {
	ep := os.Getenv("PLOYD_TEST_S3_ENDPOINT")
	if ep == "" {
		t.Skip("PLOYD_TEST_S3_ENDPOINT is not set")
	}
	bucket := os.Getenv("PLOYD_TEST_S3_BUCKET")
	if bucket == "" {
		bucket = "ployd-sync-test"
	}
	s := &objstore.S3{Endpoint: ep, Bucket: bucket, Region: "us-east-1",
		AccessKey: os.Getenv("AWS_ACCESS_KEY_ID"), SecretKey: os.Getenv("AWS_SECRET_ACCESS_KEY")}
	roundTrip(t, s, "logs/objstore-test-"+time.Now().Format("150405.000000")+".txt")
}

func TestS3SignsPathStyle(t *testing.T) {
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
	}))
	defer srv.Close()
	s := &objstore.S3{Endpoint: srv.URL, Bucket: "b", Region: "eu-west-1", AccessKey: "AKID", SecretKey: "secret",
		Now: func() time.Time { return time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC) }}
	if err := s.Put(context.Background(), "logs/a b.txt", []byte("x"), "text/plain"); err != nil {
		t.Fatal(err)
	}
	if got.URL.EscapedPath() != "/b/logs/a%20b.txt" {
		t.Fatalf("path %s", got.URL.EscapedPath())
	}
	auth := got.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKID/20261208/eu-west-1/s3/aws4_request, SignedHeaders=content-type;host;x-amz-content-sha256;x-amz-date, Signature=") ||
		got.Header.Get("X-Amz-Date") != "20261208T100000Z" || strings.Contains(auth, "secret") {
		t.Fatalf("auth %q", auth)
	}
}
