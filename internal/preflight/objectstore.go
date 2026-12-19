// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package preflight

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ObjectStore checks the S3-compatible store: HEAD on the bucket (path
// style, signed with AWS SigV4 when credentials are set).
type ObjectStore struct {
	Endpoint, Bucket, Region string
	AccessKeyID, SecretKey   string
	// BucketCreatedByChart: storage.createBucket is on, so a missing bucket
	// is fine (a later hook creates it); only reachability counts.
	BucketCreatedByChart bool
	HTTP                 *http.Client
	Now                  func() time.Time
}

func (*ObjectStore) Name() string  { return "object-store" }
func (*ObjectStore) Title() string { return "Object store" }

func (c *ObjectStore) Run(ctx context.Context) Result {
	if c.Endpoint == "" {
		return fail("storage.endpoint is not set")
	}
	if c.Bucket == "" {
		return fail("storage.bucket is not set")
	}
	u, err := url.Parse(strings.TrimSuffix(c.Endpoint, "/") + "/" + url.PathEscape(c.Bucket))
	if err != nil || u.Host == "" {
		return fail(fmt.Sprintf("storage.endpoint %q is not a URL", c.Endpoint))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, u.String(), nil)
	if err != nil {
		return fail(err.Error())
	}
	region := c.Region
	if region == "" {
		region = "us-east-1"
	}
	if c.AccessKeyID != "" {
		now := time.Now
		if c.Now != nil {
			now = c.Now
		}
		signV4(req, c.AccessKeyID, c.SecretKey, region, now().UTC())
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fail("cannot reach the object store: " + err.Error())
	}
	_ = resp.Body.Close()
	where := fmt.Sprintf("bucket %q at %s", c.Bucket, c.Endpoint)
	switch {
	case resp.StatusCode/100 == 2:
		if c.AccessKeyID == "" {
			return pass(where + " is reachable (no credentials given: write access not checked)")
		}
		return c.writeTest(ctx, hc, where, region)
	case resp.StatusCode == http.StatusNotFound && c.BucketCreatedByChart:
		return pass(where+" answers; the bucket does not exist yet and the chart creates it", "storage.createBucket is on")
	case resp.StatusCode == http.StatusNotFound:
		return fail(where + " does not exist: create it, or set storage.createBucket")
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized:
		return fail(fmt.Sprintf("%s refused the credentials (HTTP %d): Ployd needs static keys (storage.accessKeyId/secretAccessKey or storage.existingSecret); IAM roles (IRSA) are not supported", where, resp.StatusCode))
	default:
		return fail(fmt.Sprintf("%s answered HTTP %d", where, resp.StatusCode))
	}
}

// signV4 signs a body-less S3 request with AWS Signature Version 4.
func signV4(req *http.Request, keyID, secret, region string, t time.Time) {
	signV4Body(req, keyID, secret, region, t, nil)
}

// signV4Body is signV4 for a request whose body is body (the caller sets it).
func signV4Body(req *http.Request, keyID, secret, region string, t time.Time, body []byte) {
	payload := sha256.Sum256(body)
	payloadHash := hex.EncodeToString(payload[:])
	amzDate := t.Format("20060102T150405Z")
	day := t.Format("20060102")
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	host := req.URL.Host
	path := req.URL.EscapedPath()
	if path == "" {
		path = "/"
	}
	signed := "host;x-amz-content-sha256;x-amz-date"
	canonical := strings.Join([]string{
		req.Method, path, req.URL.RawQuery,
		"host:" + host + "\nx-amz-content-sha256:" + payloadHash + "\nx-amz-date:" + amzDate + "\n",
		signed, payloadHash,
	}, "\n")
	scope := day + "/" + region + "/s3/aws4_request"
	sum := sha256.Sum256([]byte(canonical))
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
	k := hmacSHA256([]byte("AWS4"+secret), day)
	k = hmacSHA256(k, region)
	k = hmacSHA256(k, "s3")
	k = hmacSHA256(k, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(k, toSign))
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s", keyID, scope, signed, sig))
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

// writeTest puts and deletes a probe object: the keys must be able to write,
// which a HEAD on the bucket does not show.
func (c *ObjectStore) writeTest(ctx context.Context, hc *http.Client, where, region string) Result {
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	var b [4]byte
	_, _ = rand.Read(b[:])
	key := strings.TrimSuffix(c.Endpoint, "/") + "/" + url.PathEscape(c.Bucket) + "/.ployd-preflight-" + hex.EncodeToString(b[:])
	do := func(method string, body []byte) (int, error) {
		req, err := http.NewRequestWithContext(ctx, method, key, bytes.NewReader(body))
		if err != nil {
			return 0, err
		}
		signV4Body(req, c.AccessKeyID, c.SecretKey, region, now().UTC(), body)
		resp, err := hc.Do(req)
		if err != nil {
			return 0, err
		}
		_ = resp.Body.Close()
		return resp.StatusCode, nil
	}
	code, err := do(http.MethodPut, []byte("ployd preflight"))
	if err != nil {
		return fail("writing a probe object: " + err.Error())
	}
	if code/100 != 2 {
		return fail(fmt.Sprintf("%s: the keys cannot write (PUT answered HTTP %d): they need s3:PutObject, s3:GetObject, s3:DeleteObject and s3:ListBucket on the bucket", where, code))
	}
	if code, err := do(http.MethodDelete, nil); err != nil || code/100 != 2 {
		return warn(where+" is reachable and writable, but the probe object could not be deleted (needs s3:DeleteObject)", key)
	}
	return pass(where + " is reachable and writable")
}
