// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
)

// apiError is an error envelope (contracts/openapi.yaml, Error) or a bare
// HTTP failure.
type apiError struct {
	Status        int
	Code, Message string
}

func (e *apiError) Error() string {
	s := fmt.Sprintf("%s (HTTP %d)", e.Message, e.Status)
	if e.Code != "" {
		s = e.Code + ": " + s
	}
	if e.Status == http.StatusUnauthorized {
		s += "; run 'ployd login'"
	}
	return s
}

func (a *app) request(ctx context.Context, method, path string, q url.Values, in any, hdr http.Header) (*http.Response, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	u := a.url + "/api/v1" + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("User-Agent", "ployd-cli/"+a.Version)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	c := a.HTTPClient
	if c == nil {
		c = http.DefaultClient
	}
	res, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 400 {
		defer res.Body.Close()
		e := &apiError{Status: res.StatusCode, Message: http.StatusText(res.StatusCode)}
		var env apiv1.Error
		if b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20)); json.Unmarshal(b, &env) == nil && env.Error.Code != "" {
			e.Code, e.Message = env.Error.Code, env.Error.Message
		}
		return nil, e
	}
	return res, nil
}

// do sends a JSON request and decodes a JSON response into out (if non-nil).
func (a *app) do(ctx context.Context, method, path string, q url.Values, in, out any) error {
	res, err := a.request(ctx, method, path, q, in, nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if out == nil || res.StatusCode == http.StatusNoContent {
		return nil
	}
	return json.NewDecoder(res.Body).Decode(out)
}

// stream reads one SSE connection, calling fn per event until it returns
// true (done) or the connection ends. lastID is updated as events arrive.
func (a *app) stream(ctx context.Context, path string, q url.Values, lastID *string, fn func(event, data string) bool) (bool, error) {
	hdr := http.Header{"Accept": {"text/event-stream"}}
	if *lastID != "" {
		hdr.Set("Last-Event-ID", *lastID)
	}
	res, err := a.request(ctx, http.MethodGet, path, q, nil, hdr)
	if err != nil {
		return false, err
	}
	defer res.Body.Close()
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(nil, 1<<20)
	var event, id string
	var data []string
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if len(data) > 0 {
				if id != "" {
					*lastID = id
				}
				if fn(event, strings.Join(data, "\n")) {
					return true, nil
				}
			}
			event, id, data = "", "", nil
		case strings.HasPrefix(line, ":"):
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(line[6:])
		case strings.HasPrefix(line, "id:"):
			id = strings.TrimSpace(line[3:])
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(line[5:], " "))
		}
	}
	return false, sc.Err()
}

// follow keeps a stream going across disconnects, resuming with
// Last-Event-ID, until fn is done, the context ends or an API error or too
// many failures in a row occur.
func (a *app) follow(ctx context.Context, path string, q url.Values, fn func(event, data string) bool) error {
	var lastID string
	fails := 0
	for {
		before := lastID
		done, err := a.stream(ctx, path, q, &lastID, fn)
		if done || ctx.Err() != nil {
			return nil
		}
		var ae *apiError
		if errors.As(err, &ae) {
			return err
		}
		if lastID != before {
			fails = 0
		} else if err != nil {
			if fails++; fails > 5 {
				return fmt.Errorf("giving up after %d reconnects: %w", fails-1, err)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(a.PollInterval):
		}
	}
}
