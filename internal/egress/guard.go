// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package egress

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"time"
)

// Resolver looks a host name up. *net.Resolver satisfies it; tests pass a
// fake.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// Guard applies a Policy to outbound connections.
type Guard struct {
	Policy Policy
	// Resolver defaults to net.DefaultResolver.
	Resolver Resolver
	// Dial connects to an address the guard has already checked ("ip:port").
	// It defaults to a net.Dialer with a 10 s timeout. Tests replace it to
	// see where a connection went.
	Dial func(ctx context.Context, network, address string) (net.Conn, error)
}

// New returns a Guard for p with the system resolver.
func New(p Policy) *Guard { return &Guard{Policy: p} }

func (g *Guard) resolver() Resolver {
	if g.Resolver != nil {
		return g.Resolver
	}
	return net.DefaultResolver
}

// Resolve returns the addresses host may be reached at. It looks the host up
// once and refuses the host when ANY address is refused, so a caller that
// connects only to these addresses (as DialContext does) cannot be steered
// to a different address by a second lookup.
func (g *Guard) Resolve(ctx context.Context, host string) ([]netip.Addr, error) {
	allowed := g.Policy.HostAllowed(host)
	if addr, literal, err := ParseHost(host); err != nil {
		return nil, err
	} else if literal {
		if d := g.Policy.check(addr, allowed); d != nil {
			d.Host = host
			return nil, d
		}
		return []netip.Addr{addr.Unmap()}, nil
	}
	addrs, err := g.resolver().LookupNetIP(ctx, "ip", normalizeHost(host))
	if err != nil {
		return nil, fmt.Errorf("egress: resolve %q: %w", host, err)
	}
	if len(addrs) == 0 {
		return nil, &DeniedError{Host: host, Reason: ReasonNoAddresses}
	}
	out := make([]netip.Addr, 0, len(addrs))
	for _, a := range addrs {
		if d := g.Policy.check(a, allowed); d != nil {
			d.Host = host
			return nil, d
		}
		out = append(out, a.Unmap())
	}
	return out, nil
}

// DialContext has net.Dialer's signature. It resolves and checks the host,
// then connects only to the checked addresses, in order, until one answers.
func (g *Guard) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, portStr, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("egress: %w", err)
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		return nil, fmt.Errorf("egress: bad port in %q", address)
	}
	addrs, err := g.Resolve(ctx, host)
	if err != nil {
		return nil, err
	}
	dial := g.Dial
	if dial == nil {
		dial = (&net.Dialer{Timeout: 10 * time.Second}).DialContext
	}
	var errs []error
	for _, a := range addrs {
		if (network == "tcp4" || network == "udp4") && !a.Is4() || (network == "tcp6" || network == "udp6") && !a.Is6() {
			continue
		}
		conn, err := dial(ctx, network, netip.AddrPortFrom(a, uint16(port)).String())
		if err == nil {
			return conn, nil
		}
		errs = append(errs, err)
	}
	if len(errs) == 0 {
		return nil, &DeniedError{Host: host, Reason: ReasonNoAddresses}
	}
	return nil, errors.Join(errs...)
}

// CheckURL refuses a URL that is not http or https, or whose host is
// refused. The connection itself is checked again by DialContext.
func (g *Guard) CheckURL(ctx context.Context, u *url.URL) error {
	if u.Scheme != "http" && u.Scheme != "https" {
		return &DeniedError{Host: u.Host, Reason: ReasonScheme}
	}
	_, err := g.Resolve(ctx, u.Hostname())
	return err
}

// DefaultMaxRedirects is how many redirects NewHTTPClient follows.
const DefaultMaxRedirects = 5

// CheckRedirect is an http.Client CheckRedirect that refuses more than max
// redirects and checks every redirect target like the first URL.
func (g *Guard) CheckRedirect(maxRedirects int) func(req *http.Request, via []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		return g.checkHop(req.Context(), len(via), maxRedirects, req.URL)
	}
}

func (g *Guard) checkHop(ctx context.Context, hop, maxRedirects int, u *url.URL) error {
	if hop > maxRedirects {
		return &DeniedError{Host: u.Host, Reason: ReasonRedirectLimit}
	}
	return g.CheckURL(ctx, u)
}

// ClientOptions tunes NewHTTPClient. The zero value is usable.
type ClientOptions struct {
	MaxRedirects int           // 0 means DefaultMaxRedirects; negative means none
	Timeout      time.Duration // whole request; 0 means 30 s
}

// NewHTTPClient returns an http.Client whose every connection goes through
// g and whose every redirect is checked. It never uses a proxy from the
// environment: a proxy would make the proxy, not Ployd, resolve the host.
func NewHTTPClient(g *Guard, o ClientOptions) *http.Client {
	maxRedirects := o.MaxRedirects
	switch {
	case maxRedirects == 0:
		maxRedirects = DefaultMaxRedirects
	case maxRedirects < 0:
		maxRedirects = 0
	}
	timeout := o.Timeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	return &http.Client{
		Timeout:       timeout,
		CheckRedirect: g.CheckRedirect(maxRedirects),
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           g.DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: time.Second,
		},
	}
}
