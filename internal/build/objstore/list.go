// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package objstore

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrExists means a create-only Put found the object already there.
var ErrExists = errors.New("objstore: already exists")

// ErrNoConditionalPut means the store does not honour If-None-Match on PUT,
// so a create-only Put cannot be relied on.
var ErrNoConditionalPut = errors.New("objstore: conditional put not supported")

// Object is one listed object.
type Object struct {
	Key      string
	Modified time.Time
}

// List returns every object whose key starts with prefix (ListObjectsV2,
// following continuation tokens).
func (s *S3) List(ctx context.Context, prefix string) ([]Object, error) {
	var out []Object
	token := ""
	for {
		q := url.Values{"list-type": {"2"}, "prefix": {prefix}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		// Encode sorts by key, which is the order SigV4 signs the query in.
		u, err := s.bucketURL(q.Encode())
		if err != nil {
			return nil, err
		}
		resp, err := s.send(ctx, http.MethodGet, u, nil, nil)
		if err != nil {
			return nil, fmt.Errorf("objstore: list %s: %w", prefix, err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("objstore: list %s: %w", prefix, err)
		}
		if resp.StatusCode/100 != 2 {
			return nil, fmt.Errorf("objstore: list %s: %s %s", prefix, resp.Status, bytes.TrimSpace(body[:min(len(body), 512)]))
		}
		var page struct {
			Truncated bool   `xml:"IsTruncated"`
			Next      string `xml:"NextContinuationToken"`
			Contents  []struct {
				Key      string `xml:"Key"`
				Modified string `xml:"LastModified"`
			} `xml:"Contents"`
		}
		if err := xml.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("objstore: list %s: %w", prefix, err)
		}
		for _, c := range page.Contents {
			t, _ := time.Parse(time.RFC3339, c.Modified)
			out = append(out, Object{Key: c.Key, Modified: t})
		}
		if !page.Truncated || page.Next == "" {
			return out, nil
		}
		token = page.Next
	}
}

// Delete removes key; a missing key is not an error.
func (s *S3) Delete(ctx context.Context, key string) error {
	u, err := s.objectURL(key)
	if err != nil {
		return err
	}
	resp, err := s.send(ctx, http.MethodDelete, u, nil, nil)
	if err != nil {
		return fmt.Errorf("objstore: delete %s: %w", key, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode/100 != 2 && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("objstore: delete %s: %s", key, resp.Status)
	}
	return nil
}

// PutIfAbsent writes key only when it does not exist (If-None-Match: *).
// It returns ErrExists when it does, and ErrNoConditionalPut when the store
// does not support the header.
func (s *S3) PutIfAbsent(ctx context.Context, key string, body []byte, contentType string) error {
	u, err := s.objectURL(key)
	if err != nil {
		return err
	}
	h := http.Header{"If-None-Match": {"*"}}
	if contentType != "" {
		h.Set("Content-Type", contentType)
	}
	resp, err := s.send(ctx, http.MethodPut, u, body, h)
	if err != nil {
		return fmt.Errorf("objstore: put %s: %w", key, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode/100 == 2:
		return nil
	case resp.StatusCode == http.StatusPreconditionFailed || resp.StatusCode == http.StatusConflict:
		return ErrExists
	case resp.StatusCode == http.StatusNotImplemented || resp.StatusCode == http.StatusMethodNotAllowed:
		return ErrNoConditionalPut
	}
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return fmt.Errorf("objstore: put %s: %s %s", key, resp.Status, strings.TrimSpace(string(msg)))
}

// bucketURL is the bucket itself, with a canonical (sorted, encoded) query.
func (s *S3) bucketURL(query string) (*url.URL, error) {
	return url.Parse(strings.TrimSuffix(s.Endpoint, "/") + "/" + uriEncode(s.Bucket) + "?" + query)
}
