// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package dns is a fake DNS server for tests (WP-17): it answers A, AAAA,
// CNAME and TXT queries over UDP and TCP from a zone the test edits, the
// way a recursive resolver would (a CNAME is followed within the zone).
package dns

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"

	"golang.org/x/net/dns/dnsmessage"
)

// Server is a running fake DNS server.
type Server struct {
	// Addr is host:port, the same for UDP and TCP.
	Addr string

	udp net.PacketConn
	tcp net.Listener

	mu    sync.Mutex
	cname map[string]string
	a     map[string][]netip.Addr
	txt   map[string][]string
}

// Start listens on 127.0.0.1 on a free port.
func Start() (*Server, error) {
	var lc net.ListenConfig
	udp, err := lc.ListenPacket(context.Background(), "udp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	tcp, err := lc.Listen(context.Background(), "tcp", udp.LocalAddr().String())
	if err != nil {
		_ = udp.Close()
		return nil, err
	}
	s := &Server{Addr: udp.LocalAddr().String(), udp: udp, tcp: tcp,
		cname: map[string]string{}, a: map[string][]netip.Addr{}, txt: map[string][]string{}}
	go s.serveUDP()
	go s.serveTCP()
	return s, nil
}

// Close stops the server.
func (s *Server) Close() {
	_ = s.udp.Close()
	_ = s.tcp.Close()
}

func key(name string) string { return strings.ToLower(strings.TrimSuffix(name, ".")) }

// SetCNAME points name at target (removing it with target "").
func (s *Server) SetCNAME(name, target string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if target == "" {
		delete(s.cname, key(name))
		return
	}
	s.cname[key(name)] = key(target)
}

// SetA sets name's addresses (IPv4 or IPv6; none removes them).
func (s *Server) SetA(name string, addrs ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var as []netip.Addr
	for _, a := range addrs {
		as = append(as, netip.MustParseAddr(a))
	}
	if len(as) == 0 {
		delete(s.a, key(name))
		return
	}
	s.a[key(name)] = as
}

// SetTXT sets name's TXT strings (none removes them).
func (s *Server) SetTXT(name string, values ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(values) == 0 {
		delete(s.txt, key(name))
		return
	}
	s.txt[key(name)] = values
}

func (s *Server) serveUDP() {
	buf := make([]byte, 1500)
	for {
		n, addr, err := s.udp.ReadFrom(buf)
		if err != nil {
			return
		}
		if out := s.answer(buf[:n]); out != nil {
			_, _ = s.udp.WriteTo(out, addr)
		}
	}
}

func (s *Server) serveTCP() {
	for {
		c, err := s.tcp.Accept()
		if err != nil {
			return
		}
		go func() {
			defer func() { _ = c.Close() }()
			for {
				var l [2]byte
				if _, err := io.ReadFull(c, l[:]); err != nil {
					return
				}
				msg := make([]byte, binary.BigEndian.Uint16(l[:]))
				if _, err := io.ReadFull(c, msg); err != nil {
					return
				}
				out := s.answer(msg)
				if out == nil {
					return
				}
				binary.BigEndian.PutUint16(l[:], uint16(len(out))) //nolint:gosec // a DNS message is < 64 KiB
				if _, err := c.Write(append(l[:], out...)); err != nil {
					return
				}
			}
		}()
	}
}

// answer builds the response to one query message.
func (s *Server) answer(in []byte) []byte {
	var p dnsmessage.Parser
	h, err := p.Start(in)
	if err != nil {
		return nil
	}
	q, err := p.Question()
	if err != nil {
		return nil
	}
	s.mu.Lock()
	answers, found := s.resolve(q)
	s.mu.Unlock()
	rh := dnsmessage.Header{ID: h.ID, Response: true, Authoritative: true, RecursionDesired: h.RecursionDesired,
		RecursionAvailable: true}
	if !found {
		rh.RCode = dnsmessage.RCodeNameError
	}
	b := dnsmessage.NewBuilder(nil, rh)
	b.EnableCompression()
	_ = b.StartQuestions()
	_ = b.Question(q)
	_ = b.StartAnswers()
	for _, a := range answers {
		hdr := dnsmessage.ResourceHeader{Name: mustName(a.name), Class: dnsmessage.ClassINET, TTL: 5}
		switch {
		case a.cname != "":
			_ = b.CNAMEResource(hdr, dnsmessage.CNAMEResource{CNAME: mustName(a.cname)})
		case a.addr.Is4():
			_ = b.AResource(hdr, dnsmessage.AResource{A: a.addr.As4()})
		case a.addr.Is6():
			_ = b.AAAAResource(hdr, dnsmessage.AAAAResource{AAAA: a.addr.As16()})
		default:
			_ = b.TXTResource(hdr, dnsmessage.TXTResource{TXT: a.txt})
		}
	}
	out, err := b.Finish()
	if err != nil {
		return nil
	}
	return out
}

type record struct {
	name, cname string
	addr        netip.Addr
	txt         []string
}

// resolve follows CNAMEs (up to 8) and returns the records of q's type;
// found is false when the name exists nowhere in the zone (NXDOMAIN).
func (s *Server) resolve(q dnsmessage.Question) (out []record, found bool) {
	name := key(q.Name.String())
	for range 8 {
		if t, ok := s.cname[name]; ok {
			found = true
			out = append(out, record{name: name, cname: t})
			if q.Type == dnsmessage.TypeCNAME {
				return out, true
			}
			name = t
			continue
		}
		break
	}
	if as, ok := s.a[name]; ok {
		found = true
		for _, a := range as {
			if (q.Type == dnsmessage.TypeA && a.Is4()) || (q.Type == dnsmessage.TypeAAAA && a.Is6()) {
				out = append(out, record{name: name, addr: a})
			}
		}
	}
	if ts, ok := s.txt[name]; ok {
		found = true
		if q.Type == dnsmessage.TypeTXT {
			for _, v := range ts { // one record a value
				out = append(out, record{name: name, txt: []string{v}})
			}
		}
	}
	return out, found || len(out) > 0
}

func mustName(n string) dnsmessage.Name {
	return dnsmessage.MustNewName(strings.TrimSuffix(n, ".") + ".")
}
