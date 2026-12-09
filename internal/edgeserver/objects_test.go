// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeserver_test

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"testing"

	"github.com/thebluefowl/ployd/contracts"
	edgev1 "github.com/thebluefowl/ployd/internal/edge/v1"
	"github.com/thebluefowl/ployd/internal/edgeserver"
)

// TestS3 writes routes/current.json to a real S3-compatible store
// (PLOYD_TEST_S3_ENDPOINT, bucket PLOYD_TEST_S3_BUCKET, created if missing)
// and reads it back.
func TestS3(t *testing.T) {
	ep := os.Getenv("PLOYD_TEST_S3_ENDPOINT")
	if ep == "" {
		t.Skip("PLOYD_TEST_S3_ENDPOINT is not set")
	}
	bucket := os.Getenv("PLOYD_TEST_S3_BUCKET")
	if bucket == "" {
		bucket = "ployd-edgeserver-test"
	}
	ctx := context.Background()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPut, ep+"/"+bucket, nil)
	if resp, err := http.DefaultClient.Do(req); err == nil {
		_ = resp.Body.Close()
	}
	s3, err := edgeserver.NewS3(edgeserver.S3Config{Endpoint: ep, Bucket: bucket, Region: "us-east-1",
		AccessKey: os.Getenv("AWS_ACCESS_KEY_ID"), SecretKey: os.Getenv("AWS_SECRET_ACCESS_KEY")})
	if err != nil {
		t.Fatal(err)
	}
	b, err := edgeserver.SnapshotJSON(&edgev1.RouteSnapshot{Revision: 7})
	if err != nil {
		t.Fatal(err)
	}
	validate(t, compile(t, contracts.RoutesSchema), b)
	if err := s3.Put(ctx, edgeserver.RoutesKey, b, "application/json"); err != nil {
		t.Fatal(err)
	}
	got, err := s3.Get(ctx, edgeserver.RoutesKey)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, b) {
		t.Fatalf("read back %q, wrote %q", got, b)
	}
}
