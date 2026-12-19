// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"encoding/binary"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
)

// --- a minimal MaxMind DB writer (format 2.0, IPv4, 24-bit records) ---

func mmdbCtrl(out *[]byte, kind byte, size int) {
	if size >= 29 {
		panic("size")
	}
	if kind <= 7 {
		*out = append(*out, kind<<5|byte(size)) //nolint:gosec // size < 29
	} else {
		*out = append(*out, byte(size), kind-7) //nolint:gosec // size < 29
	}
}

func mmdbString(out *[]byte, s string) {
	mmdbCtrl(out, 2, len(s))
	*out = append(*out, s...)
}

func mmdbUint(out *[]byte, kind byte, v uint64) {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], v)
	first := 0
	for first < 8 && b[first] == 0 {
		first++
	}
	mmdbCtrl(out, kind, 8-first)
	*out = append(*out, b[first:]...)
}

func mmdbMap(out *[]byte, n int) { mmdbCtrl(out, 7, n) }

// countryDB is a database where 1.0.0.0/8 is country and 2.0.0.0/8 has no
// country; everything else is unknown.
func countryDB(country string) []byte {
	var data []byte
	mmdbMap(&data, 1)
	mmdbString(&data, "country")
	mmdbMap(&data, 1)
	mmdbString(&data, "iso_code")
	mmdbString(&data, country)
	other := len(data)
	mmdbMap(&data, 1)
	mmdbString(&data, "continent")
	mmdbMap(&data, 1)
	mmdbString(&data, "code")
	mmdbString(&data, "EU")

	// Search tree over the first 8 bits: nodes 0..7 follow 0000 0001 or
	// 0000 0010; every other branch is "not found".
	const nodes = 8
	none := uint32(nodes)
	ptr := func(off int) uint32 { return nodes + 16 + uint32(off) } //nolint:gosec // small
	var tree []byte
	push := func(l, r uint32) {
		for _, v := range []uint32{l, r} {
			tree = append(tree, byte(v>>16), byte(v>>8), byte(v))
		}
	}
	for i := range uint32(6) {
		push(i+1, none) // bits 1..6 are 0
	}
	push(7, ptr(other)) // bit 7: 0 -> node 7, 1 -> 2.0.0.0/8 (no country)
	push(none, ptr(0))  // bit 8: 1 -> 1.0.0.0/8

	db := append(tree, make([]byte, 16)...)
	db = append(db, data...)
	db = append(db, "\xAB\xCD\xEFMaxMind.com"...)
	var meta []byte
	mmdbMap(&meta, 9)
	mmdbString(&meta, "binary_format_major_version")
	mmdbUint(&meta, 5, 2)
	mmdbString(&meta, "binary_format_minor_version")
	mmdbUint(&meta, 5, 0)
	mmdbString(&meta, "build_epoch")
	mmdbUint(&meta, 9, 1_765_000_000)
	mmdbString(&meta, "database_type")
	mmdbString(&meta, "Ployd-Test-Country")
	mmdbString(&meta, "description")
	mmdbMap(&meta, 0)
	mmdbString(&meta, "ip_version")
	mmdbUint(&meta, 5, 4)
	mmdbString(&meta, "languages")
	mmdbCtrl(&meta, 11, 0)
	mmdbString(&meta, "node_count")
	mmdbUint(&meta, 6, nodes)
	mmdbString(&meta, "record_size")
	mmdbUint(&meta, 5, 24)
	return append(db, meta...)
}

func header(pairs ...string) http.Header {
	h := http.Header{}
	for i := 0; i+1 < len(pairs); i += 2 {
		h.Add(pairs[i], pairs[i+1])
	}
	return h
}

func TestGeoLooksUpTheCountry(t *testing.T) {
	geo, err := GeoFromBytes(countryDB("sg"))
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := geo.Country(netip.MustParseAddr("1.2.3.4")); !ok || c != "SG" {
		t.Errorf("1.2.3.4 = %q %v", c, ok)
	}
	if _, ok := geo.Country(netip.MustParseAddr("2.2.3.4")); ok {
		t.Error("a record with no country answered")
	}
	if _, ok := geo.Country(netip.MustParseAddr("9.9.9.9")); ok {
		t.Error("an address outside the database answered")
	}
}

func TestTheClientIsTheLastForwardedForEntry(t *testing.T) {
	h := header("X-Forwarded-For", "9.9.9.9, 1.1.1.1", "X-Forwarded-For", "1.2.3.4")
	if ip, ok := ClientIP(h); !ok || ip != netip.MustParseAddr("1.2.3.4") {
		t.Errorf("ClientIP = %v %v", ip, ok)
	}
	if _, ok := ClientIP(header("X-Forwarded-For", "junk")); ok {
		t.Error("junk is not an address")
	}
	if _, ok := ClientIP(http.Header{}); ok {
		t.Error("no header, no client")
	}
}

func TestGeoApplySetsOrRemovesTheHeader(t *testing.T) {
	geo, err := GeoFromBytes(countryDB("SG"))
	if err != nil {
		t.Fatal(err)
	}
	// A forged header is replaced by the lookup...
	h := header(CountryHeader, "US", "X-Forwarded-For", "1.2.3.4")
	geo.Apply(h)
	mustEq(t, "looked up", h.Get(CountryHeader), "SG")
	// ...and dropped when the lookup finds nothing,
	h = header(CountryHeader, "US", "X-Forwarded-For", "9.9.9.9")
	geo.Apply(h)
	mustEq(t, "unknown", h.Get(CountryHeader), "")
	// or when there is no database (a nil Geo too).
	for _, g := range []*Geo{{}, nil} {
		h = header(CountryHeader, "US", "X-Forwarded-For", "1.2.3.4")
		g.Apply(h)
		mustEq(t, "no database", h.Get(CountryHeader), "")
	}
}

func TestAMissingOrBadDatabaseMeansNoGeo(t *testing.T) {
	mustEq(t, "unset", OpenGeo("").Enabled(), false)
	mustEq(t, "missing", OpenGeo("/nonexistent/geo.mmdb").Enabled(), false)
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.mmdb")
	if err := os.WriteFile(bad, []byte("not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustEq(t, "bad", OpenGeo(bad).Enabled(), false)
	good := filepath.Join(dir, "good.mmdb")
	if err := os.WriteFile(good, countryDB("DE"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustEq(t, "good", OpenGeo(good).Enabled(), true)
}
