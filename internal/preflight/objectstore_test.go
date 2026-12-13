// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package preflight

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// AWS's published SigV4 example "GET Bucket Lifecycle" (S3 API reference,
// "Examples: Signature Calculations in AWS Signature Version 4").
func TestSignV4MatchesAWSExample(t *testing.T) {
	req, _ := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/?lifecycle=", nil)
	signV4(req, "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "us-east-1",
		time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC))
	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, " +
		"SignedHeaders=host;x-amz-content-sha256;x-amz-date, " +
		"Signature=fea454ca298b7da1c68078a5d1bdbfbbe0d65c699e0f91ac7a200a0136783543"
	if got := req.Header.Get("Authorization"); got != want {
		t.Errorf("Authorization\n got %s\nwant %s", got, want)
	}
}

func storeServer(t *testing.T, status int, seen *http.Request) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seen.Method == "" { // the first request: the HEAD on the bucket
			*seen = *r.Clone(context.Background())
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestObjectStore(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		create  bool
		want    Status
		message string
	}{
		{"bucket exists", 200, false, Pass, "is reachable"},
		{"bucket missing", 404, false, Fail, "does not exist"},
		{"bucket missing, chart creates it", 404, true, Pass, "creates it"},
		{"bad credentials", 403, false, Fail, "refused the credentials"},
		{"server error", 500, false, Fail, "HTTP 500"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var seen http.Request
			url := storeServer(t, tc.status, &seen)
			res := (&ObjectStore{Endpoint: url, Bucket: "ployd", AccessKeyID: "k", SecretKey: "s", BucketCreatedByChart: tc.create}).Run(context.Background())
			if res.Status != tc.want || !strings.Contains(res.Message, tc.message) {
				t.Fatalf("got %s %q", res.Status, res.Message)
			}
			if seen.Method != http.MethodHead || seen.URL.Path != "/ployd" {
				t.Errorf("request %s %s, want HEAD /ployd", seen.Method, seen.URL.Path)
			}
			if !strings.HasPrefix(seen.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=k/") {
				t.Errorf("not signed: %q", seen.Header.Get("Authorization"))
			}
		})
	}
}

func TestObjectStoreUnsignedWithoutCredentials(t *testing.T) {
	var seen http.Request
	url := storeServer(t, 200, &seen)
	if res := (&ObjectStore{Endpoint: url + "/", Bucket: "b"}).Run(context.Background()); res.Status != Pass {
		t.Fatal(res)
	}
	if seen.Header.Get("Authorization") != "" {
		t.Error("signed without credentials")
	}
}

func TestObjectStoreUnreachableAndUnset(t *testing.T) {
	if res := (&ObjectStore{Bucket: "b"}).Run(context.Background()); res.Status != Fail || !strings.Contains(res.Message, "endpoint is not set") {
		t.Fatal(res)
	}
	res := (&ObjectStore{Endpoint: "http://" + freeAddr(t), Bucket: "b"}).Run(context.Background())
	if res.Status != Fail || !strings.Contains(res.Message, "cannot reach") {
		t.Fatal(res)
	}
}

// Against a real store when one is configured (CI's SeaweedFS jobs).
func TestObjectStoreSeaweedFS(t *testing.T) {
	ep := os.Getenv("PLOYD_TEST_S3_ENDPOINT")
	if ep == "" {
		t.Skip("PLOYD_TEST_S3_ENDPOINT not set")
	}
	res := (&ObjectStore{Endpoint: ep, Bucket: "ployd-preflight-missing", AccessKeyID: "any", SecretKey: "any", BucketCreatedByChart: true}).Run(context.Background())
	if res.Status != Pass {
		t.Fatal(res)
	}
}

func TestObjectStoreWriteTest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		put    int
		want   Status
		expect string
	}{
		{"writable", 200, Pass, "writable"},
		{"read-only keys", 403, Fail, "cannot write"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut {
					w.WriteHeader(tc.put)
					return
				}
				w.WriteHeader(200)
			}))
			defer srv.Close()
			res := (&ObjectStore{Endpoint: srv.URL, Bucket: "ployd", AccessKeyID: "k", SecretKey: "s"}).Run(context.Background())
			if res.Status != tc.want || !strings.Contains(res.Message, tc.expect) {
				t.Fatalf("got %s %q", res.Status, res.Message)
			}
		})
	}
}
