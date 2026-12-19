// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/thebluefowl/ployd/internal/egress"
)

// Proxy forwards rewrites to external URLs. Every connection goes through
// the outbound guard (internal/egress): the target is resolved and checked
// before the request, and the dialer checks again and pins the address it
// connects to, so a rewrite can never reach a private, link-local,
// loopback, metadata or cluster address. Redirects from the target are
// passed to the browser, never followed here.
type Proxy struct {
	guard   *egress.Guard
	client  *http.Client
	timeout time.Duration
	geo     *Geo
}

// NewProxy returns a Proxy whose requests get timeout to produce response
// headers; geo may be nil.
func NewProxy(g *egress.Guard, timeout time.Duration, geo *Geo) *Proxy {
	c := egress.NewHTTPClient(g, egress.ClientOptions{})
	c.Timeout = 0 // the whole-request timeout would cut a long download
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if t, ok := c.Transport.(*http.Transport); ok {
		t.DisableCompression = true // pass the target's encoding through untouched
	}
	return &Proxy{guard: g, client: c, timeout: timeout, geo: geo}
}

var hopByHop = []string{
	"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
	"Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

// stripHopByHop removes the headers that describe one connection, and any
// the Connection header names.
func stripHopByHop(h http.Header) {
	for _, v := range h.Values("Connection") {
		for name := range strings.SplitSeq(v, ",") {
			if name = strings.TrimSpace(name); name != "" {
				h.Del(name)
			}
		}
	}
	for _, n := range hopByHop {
		h.Del(n)
	}
}

// stripAccessCookie removes our access cookie from the Cookie header of a
// request that leaves the edge.
func stripAccessCookie(h http.Header) {
	vals := h.Values("Cookie")
	if len(vals) == 0 {
		return
	}
	// Only the first Cookie header is read, as the Rust edge does.
	if rest := stripCookie(vals[0]); rest == "" {
		h.Del("Cookie")
	} else {
		h.Set("Cookie", rest)
	}
}

// pathAndQuery is the request target as the client sent it.
func pathAndQuery(r *http.Request) string {
	if strings.HasPrefix(r.RequestURI, "/") {
		return r.RequestURI
	}
	if p := r.URL.RequestURI(); strings.HasPrefix(p, "/") {
		return p
	}
	return "/"
}

// outbound builds the request to send on: the client's method, headers
// and body, bound to ctx.
func outbound(ctx context.Context, r *http.Request, target string) (*http.Request, error) {
	body := r.Body
	if r.ContentLength == 0 || body == nil {
		body = http.NoBody
	}
	out, err := http.NewRequestWithContext(ctx, r.Method, target, body) //nolint:gosec // target passed the egress guard
	if err != nil {
		return nil, err
	}
	out.ContentLength = r.ContentLength
	out.Header = r.Header.Clone()
	stripHopByHop(out.Header)
	stripAccessCookie(out.Header)
	return out, nil
}

// Forward sends r to target (an absolute http(s) URL, query included) and
// writes the answer; it returns the status it wrote.
func (p *Proxy) Forward(w http.ResponseWriter, r *http.Request, target string) int {
	u, err := url.Parse(target)
	if err != nil {
		// A destination the guard cannot even read (an IPv6 zone, say)
		// is not one it can approve.
		log.Printf("proxy rewrite refused: %v", err)
		return refused(w)
	}
	if err = p.guard.CheckURL(r.Context(), u); err != nil {
		var denied *egress.DeniedError
		if errors.As(err, &denied) {
			log.Printf("proxy rewrite refused: %v", denied)
			return refused(w)
		}
		return text(w, http.StatusBadGateway, "Bad gateway\n")
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	out, err := outbound(ctx, r, target)
	if err != nil {
		return text(w, http.StatusBadGateway, "Bad gateway\n")
	}
	out.Header.Del("Host")
	if r.Host != "" {
		out.Header.Set("X-Forwarded-Host", r.Host)
	}
	p.geo.Apply(out.Header)

	var timedOut atomic.Bool
	timer := time.AfterFunc(p.timeout, func() { timedOut.Store(true); cancel() })
	resp, err := p.client.Do(out) //nolint:gosec // the client dials only through the egress guard
	timer.Stop()
	if err != nil {
		var denied *egress.DeniedError
		switch {
		case timedOut.Load():
			return text(w, http.StatusGatewayTimeout, "Gateway timeout\n")
		case errors.As(err, &denied):
			return refused(w)
		}
		log.Printf("proxy rewrite to %q: %v", target, err) //nolint:gosec // quoted
		return text(w, http.StatusBadGateway, "Bad gateway\n")
	}
	defer func() { _ = resp.Body.Close() }()
	return relay(w, resp)
}

func refused(w http.ResponseWriter) int {
	w.Header().Set("X-Ployd-Error", "egress-refused")
	return text(w, http.StatusBadGateway, "Bad gateway: the rewrite target is not allowed\n")
}

// relay writes resp to w: its headers (without the hop-by-hop ones), its
// status and its body, flushing as it goes when the length is unknown so
// streams stay streams.
func relay(w http.ResponseWriter, resp *http.Response) int {
	h := w.Header()
	for k, v := range resp.Header {
		h[k] = v
	}
	stripHopByHop(h)
	w.WriteHeader(resp.StatusCode)
	rc := http.NewResponseController(w)
	stream := resp.ContentLength < 0
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				break
			}
			if stream {
				_ = rc.Flush()
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				log.Printf("relaying body: %v", err)
			}
			break
		}
	}
	return resp.StatusCode
}
