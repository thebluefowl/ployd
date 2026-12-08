// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package egress

import (
	"net/netip"
	"strconv"
	"strings"
)

// ParseHost reads a URL or dial host. It returns the address when the host
// is an IP literal, including the legacy spellings libc's inet_aton accepts
// ("2130706433", "0x7f.1", "017700000001" are all 127.0.0.1), so that such a
// host is checked as the address a client would really connect to and is
// never sent to DNS. ok is false for a host name. A host that looks numeric
// but is not a valid address, or an IPv6 literal with a zone, is an error.
func ParseHost(host string) (addr netip.Addr, ok bool, err *DeniedError) {
	h := strings.TrimSuffix(strings.TrimSpace(host), ".")
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	invalid := &DeniedError{Host: host, Reason: ReasonInvalidHost}
	if h == "" {
		return netip.Addr{}, false, invalid
	}
	if strings.Contains(h, ":") || strings.Contains(h, "%") {
		a, perr := netip.ParseAddr(h)
		if perr != nil || a.Zone() != "" {
			return netip.Addr{}, false, invalid
		}
		return a, true, nil
	}
	parts := strings.Split(h, ".")
	numeric := true
	for _, p := range parts {
		if !isNumericPart(p) {
			numeric = false
			break
		}
	}
	if !numeric {
		return netip.Addr{}, false, nil
	}
	a, good := parseLegacyIPv4(parts)
	if !good {
		return netip.Addr{}, false, invalid
	}
	return a, true, nil
}

func isNumericPart(p string) bool {
	if p == "" {
		return false
	}
	if rest, hex := strings.CutPrefix(strings.ToLower(p), "0x"); hex {
		for _, c := range rest {
			if !strings.ContainsRune("0123456789abcdef", c) {
				return false
			}
		}
		return true
	}
	for _, c := range p {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// parseLegacyIPv4 follows inet_aton: one to four parts, each decimal, octal
// (leading 0) or hex (0x); the last part fills the remaining bytes.
func parseLegacyIPv4(parts []string) (netip.Addr, bool) {
	if len(parts) < 1 || len(parts) > 4 {
		return netip.Addr{}, false
	}
	vals := make([]uint64, len(parts))
	for i, p := range parts {
		base, digits := 10, p
		switch lp := strings.ToLower(p); {
		case strings.HasPrefix(lp, "0x"):
			base, digits = 16, lp[2:]
			if digits == "" {
				digits = "0"
			}
		case len(p) > 1 && p[0] == '0':
			base, digits = 8, p[1:]
		}
		v, err := strconv.ParseUint(digits, base, 32)
		if err != nil {
			return netip.Addr{}, false
		}
		vals[i] = v
	}
	var n uint64
	for i := 0; i < len(vals)-1; i++ {
		if vals[i] > 0xff {
			return netip.Addr{}, false
		}
		n |= vals[i] << (24 - 8*uint(i))
	}
	lastBits := 8 * uint(5-len(vals))
	last := vals[len(vals)-1]
	if lastBits < 32 && last >= 1<<lastBits {
		return netip.Addr{}, false
	}
	n |= last
	// n < 1<<32 (each part was range-checked above).
	return netip.AddrFrom4([4]byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}), true //nolint:gosec // see above
}
