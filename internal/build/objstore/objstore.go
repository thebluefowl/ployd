// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package objstore is the small S3 client ployd-build needs: put, get and
// head of whole objects (build logs, manifest checks and copies), path-style,
// signed with AWS Signature Version 4. It is deliberately tiny so the
// builder does not pull in a full SDK.
package objstore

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
	"sort"
	"strings"
	"time"
)

// ErrNotFound means the object does not exist.
var ErrNotFound = errors.New("objstore: not found")

// Store reads and writes objects in one bucket.
type Store interface {
	Put(ctx context.Context, key string, body []byte, contentType string) error
	Get(ctx context.Context, key string) ([]byte, error)
	Exists(ctx context.Context, key string) (bool, error)
}

// S3 is a Store over an S3-compatible endpoint (SeaweedFS, MinIO, AWS).
type S3 struct {
	Endpoint  string // e.g. http://seaweedfs.seaweedfs:8333
	Bucket    string
	Region    string
	AccessKey string
	SecretKey string
	HTTP      *http.Client
	Now       func() time.Time
}

// FromEnv reads PLOYD_S3_ENDPOINT, PLOYD_S3_BUCKET (default ployd),
// PLOYD_S3_REGION (default us-east-1), AWS_ACCESS_KEY_ID and
// AWS_SECRET_ACCESS_KEY. ok is false when no endpoint is set.
func FromEnv() (*S3, bool) {
	ep := os.Getenv("PLOYD_S3_ENDPOINT")
	if ep == "" {
		return nil, false
	}
	return &S3{
		Endpoint:  ep,
		Bucket:    envOr("PLOYD_S3_BUCKET", "ployd"),
		Region:    envOr("PLOYD_S3_REGION", "us-east-1"),
		AccessKey: os.Getenv("AWS_ACCESS_KEY_ID"),
		SecretKey: os.Getenv("AWS_SECRET_ACCESS_KEY"),
	}, true
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func (s *S3) client() *http.Client {
	if s.HTTP != nil {
		return s.HTTP
	}
	return &http.Client{Timeout: 2 * time.Minute}
}

func (s *S3) objectURL(key string) (*url.URL, error) {
	segs := append([]string{s.Bucket}, strings.Split(key, "/")...)
	for i, p := range segs {
		segs[i] = uriEncode(p)
	}
	return url.Parse(strings.TrimSuffix(s.Endpoint, "/") + "/" + strings.Join(segs, "/"))
}

func (s *S3) do(ctx context.Context, method, key string, body []byte, contentType string) (*http.Response, error) {
	u, err := s.objectURL(key)
	if err != nil {
		return nil, err
	}
	var h http.Header
	if contentType != "" {
		h = http.Header{"Content-Type": {contentType}}
	}
	return s.send(ctx, method, u, body, h)
}

// send signs and sends one request with extra headers.
func (s *S3) send(ctx context.Context, method string, u *url.URL, body []byte, extra http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if body == nil {
		req.Body = http.NoBody
	}
	req.ContentLength = int64(len(body))
	for k, v := range extra {
		req.Header[k] = v
	}
	s.sign(req, body)
	return s.client().Do(req)
}

// Put writes key.
func (s *S3) Put(ctx context.Context, key string, body []byte, contentType string) error {
	resp, err := s.do(ctx, http.MethodPut, key, body, contentType)
	if err != nil {
		return fmt.Errorf("objstore: put %s: %w", key, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("objstore: put %s: %s %s", key, resp.Status, msg)
	}
	return nil
}

// Get reads key.
func (s *S3) Get(ctx context.Context, key string) ([]byte, error) {
	resp, err := s.do(ctx, http.MethodGet, key, nil, "")
	if err != nil {
		return nil, fmt.Errorf("objstore: get %s: %w", key, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, ErrNotFound
	case resp.StatusCode/100 != 2:
		return nil, fmt.Errorf("objstore: get %s: %s", key, resp.Status)
	}
	return io.ReadAll(resp.Body)
}

// Exists reports whether key exists (HEAD).
func (s *S3) Exists(ctx context.Context, key string) (bool, error) {
	resp, err := s.do(ctx, http.MethodHead, key, nil, "")
	if err != nil {
		return false, fmt.Errorf("objstore: head %s: %w", key, err)
	}
	_ = resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return false, nil
	case resp.StatusCode/100 != 2:
		return false, fmt.Errorf("objstore: head %s: %s", key, resp.Status)
	}
	return true, nil
}

// sign adds SigV4 headers; without credentials the request goes unsigned.
func (s *S3) sign(req *http.Request, body []byte) {
	sum := sha256.Sum256(body)
	payload := hex.EncodeToString(sum[:])
	req.Header.Set("X-Amz-Content-Sha256", payload)
	if s.AccessKey == "" {
		return
	}
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	t := now().UTC()
	amzDate := t.Format("20060102T150405Z")
	day := t.Format("20060102")
	req.Header.Set("X-Amz-Date", amzDate)
	region := s.Region
	if region == "" {
		region = "us-east-1"
	}

	names := []string{"host", "x-amz-content-sha256", "x-amz-date"}
	if req.Header.Get("Content-Type") != "" {
		names = append(names, "content-type")
	}
	sort.Strings(names)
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
	scope := day + "/" + region + "/s3/aws4_request"
	ch := sha256.Sum256([]byte(canon))
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(ch[:])
	k := hmacSHA256([]byte("AWS4"+s.SecretKey), day)
	k = hmacSHA256(k, region)
	k = hmacSHA256(k, "s3")
	k = hmacSHA256(k, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(k, toSign))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+s.AccessKey+"/"+scope+
		", SignedHeaders="+signed+", Signature="+sig)
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

// uriEncode escapes one path segment the way SigV4 expects (RFC 3986
// unreserved characters kept).
func uriEncode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// Memory is an in-memory Store for tests.
type Memory struct {
	mu   chan struct{}
	objs map[string][]byte
}

// NewMemory returns an empty in-memory store.
func NewMemory() *Memory { return &Memory{mu: make(chan struct{}, 1), objs: map[string][]byte{}} }

func (m *Memory) lock()   { m.mu <- struct{}{} }
func (m *Memory) unlock() { <-m.mu }

// Put stores a copy of body.
func (m *Memory) Put(_ context.Context, key string, body []byte, _ string) error {
	m.lock()
	defer m.unlock()
	m.objs[key] = bytes.Clone(body)
	return nil
}

// Get returns a copy of key.
func (m *Memory) Get(_ context.Context, key string) ([]byte, error) {
	m.lock()
	defer m.unlock()
	b, ok := m.objs[key]
	if !ok {
		return nil, ErrNotFound
	}
	return bytes.Clone(b), nil
}

// Exists reports whether key is stored.
func (m *Memory) Exists(_ context.Context, key string) (bool, error) {
	m.lock()
	defer m.unlock()
	_, ok := m.objs[key]
	return ok, nil
}
