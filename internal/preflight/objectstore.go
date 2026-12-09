// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package preflight

import (
	"context"
	"crypto/hmac"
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
	if c.AccessKeyID != "" {
		now := time.Now
		if c.Now != nil {
			now = c.Now
		}
		region := c.Region
		if region == "" {
			region = "us-east-1"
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
		return pass(where + " is reachable")
	case resp.StatusCode == http.StatusNotFound && c.BucketCreatedByChart:
		return pass(where+" answers; the bucket does not exist yet and the chart creates it", "storage.createBucket is on")
	case resp.StatusCode == http.StatusNotFound:
		return fail(where + " does not exist: create it, or set storage.createBucket")
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized:
		return fail(fmt.Sprintf("%s refused the credentials (HTTP %d): check storage.accessKeyId/secretAccessKey or storage.existingSecret", where, resp.StatusCode))
	default:
		return fail(fmt.Sprintf("%s answered HTTP %d", where, resp.StatusCode))
	}
}

// emptySHA256 is the SHA-256 of an empty body.
const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// signV4 signs a body-less S3 request with AWS Signature Version 4.
func signV4(req *http.Request, keyID, secret, region string, t time.Time) {
	amzDate := t.Format("20060102T150405Z")
	day := t.Format("20060102")
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", emptySHA256)
	host := req.URL.Host
	path := req.URL.EscapedPath()
	if path == "" {
		path = "/"
	}
	signed := "host;x-amz-content-sha256;x-amz-date"
	canonical := strings.Join([]string{
		req.Method, path, req.URL.RawQuery,
		"host:" + host + "\nx-amz-content-sha256:" + emptySHA256 + "\nx-amz-date:" + amzDate + "\n",
		signed, emptySHA256,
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
