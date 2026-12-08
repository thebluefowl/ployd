// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeserver

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// RoutesKey is where the route map is written in object storage
// (contracts/routes.schema.json).
const RoutesKey = "routes/current.json"

// ObjectStore is the slice of object storage the edge server needs: one
// whole-object PUT. S3 is the production implementation; Memory is for
// tests.
type ObjectStore interface {
	Put(ctx context.Context, key string, body []byte, contentType string) error
}

// Memory is an in-memory ObjectStore.
type Memory struct {
	mu      sync.Mutex
	objects map[string][]byte
	puts    int
}

// NewMemory returns an empty in-memory store.
func NewMemory() *Memory { return &Memory{objects: map[string][]byte{}} }

// Put stores a copy of body under key.
func (m *Memory) Put(_ context.Context, key string, body []byte, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[key] = bytes.Clone(body)
	m.puts++
	return nil
}

// Get returns the object under key.
func (m *Memory) Get(key string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objects[key]
	return bytes.Clone(b), ok
}

// Puts is how many Put calls succeeded.
func (m *Memory) Puts() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.puts
}

// S3Config addresses an S3-compatible bucket, path-style (SeaweedFS,
// MinIO, AWS).
type S3Config struct {
	Endpoint  string // e.g. http://seaweedfs-s3.seaweedfs:8333
	Bucket    string
	Region    string
	AccessKey string
	SecretKey string
}

// S3ConfigFromEnv reads PLOYD_S3_ENDPOINT, PLOYD_S3_BUCKET (default
// "ployd"), PLOYD_S3_REGION (default us-east-1), AWS_ACCESS_KEY_ID and
// AWS_SECRET_ACCESS_KEY. ok is false when no endpoint is set.
func S3ConfigFromEnv() (cfg S3Config, ok bool) {
	cfg = S3Config{
		Endpoint:  os.Getenv("PLOYD_S3_ENDPOINT"),
		Bucket:    envOr("PLOYD_S3_BUCKET", "ployd"),
		Region:    envOr("PLOYD_S3_REGION", "us-east-1"),
		AccessKey: os.Getenv("AWS_ACCESS_KEY_ID"),
		SecretKey: os.Getenv("AWS_SECRET_ACCESS_KEY"),
	}
	return cfg, cfg.Endpoint != ""
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// S3 is a minimal S3 client (PUT and GET of whole objects, AWS Signature
// V4, path-style). The edge server writes one small object, so a full SDK
// is not worth the dependency. Requests are unsigned when no access key is
// set (SeaweedFS without auth).
type S3 struct {
	cfg    S3Config
	base   *url.URL
	client *http.Client
	now    func() time.Time
}

// NewS3 returns a client for cfg.
func NewS3(cfg S3Config) (*S3, error) {
	u, err := url.Parse(strings.TrimRight(cfg.Endpoint, "/"))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("edgeserver: bad S3 endpoint %q", cfg.Endpoint)
	}
	if cfg.Bucket == "" {
		return nil, errors.New("edgeserver: S3 bucket is empty")
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	return &S3{cfg: cfg, base: u, client: &http.Client{Timeout: 30 * time.Second}, now: time.Now}, nil
}

// Put uploads body to key.
func (s *S3) Put(ctx context.Context, key string, body []byte, contentType string) error {
	resp, err := s.do(ctx, http.MethodPut, key, body, contentType)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("edgeserver: S3 PUT %s: %s: %s", key, resp.Status, bytes.TrimSpace(msg))
	}
	return nil
}

// Get downloads key.
func (s *S3) Get(ctx context.Context, key string) ([]byte, error) {
	resp, err := s.do(ctx, http.MethodGet, key, nil, "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("edgeserver: S3 GET %s: %s", key, resp.Status)
	}
	return b, nil
}

func (s *S3) do(ctx context.Context, method, key string, body []byte, contentType string) (*http.Response, error) {
	u := *s.base
	u.Path = strings.TrimRight(u.Path, "/") + "/" + s.cfg.Bucket + "/" + key
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if body == nil {
		req.Body = http.NoBody
	}
	req.ContentLength = int64(len(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	s.sign(req, body)
	return s.client.Do(req)
}

// sign adds AWS Signature V4 headers.
func (s *S3) sign(req *http.Request, body []byte) {
	sum := sha256.Sum256(body)
	payload := hex.EncodeToString(sum[:])
	t := s.now().UTC()
	amzDate := t.Format("20060102T150405Z")
	day := t.Format("20060102")
	req.Header.Set("X-Amz-Content-Sha256", payload)
	req.Header.Set("X-Amz-Date", amzDate)
	if s.cfg.AccessKey == "" {
		return
	}
	names := []string{"host", "x-amz-content-sha256", "x-amz-date"}
	if req.Header.Get("Content-Type") != "" {
		names = []string{"content-type", "host", "x-amz-content-sha256", "x-amz-date"}
	}
	var canonHeaders strings.Builder
	for _, n := range names {
		v := req.Header.Get(n)
		if n == "host" {
			v = req.URL.Host
		}
		canonHeaders.WriteString(n + ":" + strings.TrimSpace(v) + "\n")
	}
	signed := strings.Join(names, ";")
	canon := strings.Join([]string{req.Method, req.URL.EscapedPath(), req.URL.RawQuery,
		canonHeaders.String(), signed, payload}, "\n")
	scope := day + "/" + s.cfg.Region + "/s3/aws4_request"
	ch := sha256.Sum256([]byte(canon))
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(ch[:])
	k := hmacSHA256([]byte("AWS4"+s.cfg.SecretKey), day)
	k = hmacSHA256(k, s.cfg.Region)
	k = hmacSHA256(k, "s3")
	k = hmacSHA256(k, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(k, toSign))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+s.cfg.AccessKey+"/"+scope+
		", SignedHeaders="+signed+", Signature="+sig)
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}
