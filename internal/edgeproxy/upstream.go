// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"
)

// Forwarding to a server-app preview's in-cluster Service (WP-14). The
// target comes from the route map ployd-api computes, never from a request,
// so it does not go through the outbound guard (which refuses cluster
// addresses by design): the edge is the preview's front door, as the
// Gateway is for production.

const (
	// defaultUpstreamTimeout is the default [server] route_timeout.
	defaultUpstreamTimeout = 60 * time.Second
	// connectRetry is how long a request held for a wake keeps retrying a
	// refused connection (the Service's endpoints can trail the pod's
	// readiness).
	connectRetry = 3 * time.Second
	retryEvery   = 100 * time.Millisecond
)

// Upstream forwards requests to preview Services.
type Upstream struct{ client *http.Client }

// NewUpstream returns an Upstream with its own connection pool.
func NewUpstream() *Upstream {
	return &Upstream{client: &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			IdleConnTimeout:     30 * time.Second,
			MaxIdleConnsPerHost: 64,
			DisableCompression:  true, // pass the app's encoding through untouched
		},
	}}
}

// Forward sends r to http://host:port with its path and query and writes the
// answer. A request with no body that was held for a wake (retry) retries a
// refused connection for a few seconds. It returns the status it wrote.
func (u *Upstream) Forward(w http.ResponseWriter, r *http.Request, host string, port uint16, timeout time.Duration, retry bool, geo *Geo) int {
	target := "http://" + net.JoinHostPort(host, strconv.Itoa(int(port))) + pathAndQuery(r)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	var timedOut atomic.Bool
	timer := time.AfterFunc(timeout, func() { timedOut.Store(true); cancel() })
	defer timer.Stop()
	replay := retry && (r.Method == http.MethodGet || r.Method == http.MethodHead)
	started := time.Now()
	for {
		out, err := outbound(ctx, r, target)
		if err != nil {
			return text(w, http.StatusBadGateway, "Bad gateway\n")
		}
		out.Host = r.Host // the app sees its own hostname, as behind the Gateway
		if r.Host != "" {
			out.Header.Set("X-Forwarded-Host", r.Host)
		}
		if out.Header.Get("X-Forwarded-Proto") == "" {
			out.Header.Set("X-Forwarded-Proto", "https")
		}
		geo.Apply(out.Header) // a nil Geo still removes a forged header
		resp, err := u.client.Do(out)
		switch {
		case err == nil:
			timer.Stop() // the timeout is for the answer to start, not to finish
			defer func() { _ = resp.Body.Close() }()
			return relay(w, resp)
		case timedOut.Load():
			return text(w, http.StatusGatewayTimeout, "The preview did not answer in time.\n")
		case replay && isConnectError(err) && time.Since(started) < connectRetry:
			select {
			case <-time.After(retryEvery):
			case <-ctx.Done():
			}
		default:
			log.Printf("preview upstream %s:%d: %v", host, port, err)
			return text(w, http.StatusBadGateway, "The preview did not answer.\n")
		}
	}
}

func isConnectError(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}
