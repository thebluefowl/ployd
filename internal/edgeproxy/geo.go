// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"log"
	"net/http"
	"net/netip"
	"strings"

	"github.com/oschwald/maxminddb-golang/v2"
)

// Geo headers (WP-16): the client's country, looked up in an optional
// MaxMind-format database (GeoLite2 Country, DB-IP Lite Country, ...) named
// by PLOYD_EDGE_GEOIP_DB, is put on the requests ployd-edge forwards as
// x-ployd-ip-country (ISO 3166-1 alpha-2), which @ployd/functions'
// geolocation() reads. Country only. Without a database (unset, missing or
// unreadable) no geo header is sent at all. A client-supplied header of that
// name is always removed first, so it can never be forged.
//
// The client is the last X-Forwarded-For entry: the address the Gateway
// (Envoy) appended from the connection it accepted; earlier entries are
// whatever the client sent.

// CountryHeader is the header ployd-edge sets.
const CountryHeader = "X-Ployd-Ip-Country"

// Geo is a loaded database, or none (the zero value).
type Geo struct{ reader *maxminddb.Reader }

// OpenGeo opens the database at path; "" means none, and a missing or
// unreadable file is logged and means no geo headers (the edge serves
// regardless).
func OpenGeo(path string) *Geo {
	if path == "" {
		return &Geo{}
	}
	r, err := maxminddb.Open(path)
	if err != nil {
		log.Printf("GeoIP database %s not loaded, no geo headers: %v", path, err)
		return &Geo{}
	}
	log.Printf("GeoIP database %s loaded (%s)", path, r.Metadata.DatabaseType)
	return &Geo{r}
}

// GeoFromBytes reads a database held in memory (tests).
func GeoFromBytes(b []byte) (*Geo, error) {
	r, err := maxminddb.OpenBytes(b)
	if err != nil {
		return nil, err
	}
	return &Geo{r}, nil
}

// Enabled reports whether a database is loaded.
func (g *Geo) Enabled() bool { return g != nil && g.reader != nil }

// Country is the ISO code of ip, when the database has one.
func (g *Geo) Country(ip netip.Addr) (string, bool) {
	if !g.Enabled() {
		return "", false
	}
	var c string
	if err := g.reader.Lookup(ip).DecodePath(&c, "country", "iso_code"); err != nil || len(c) != 2 {
		return "", false
	}
	for i := 0; i < 2; i++ {
		if b := c[i]; (b < 'a' || b > 'z') && (b < 'A' || b > 'Z') {
			return "", false
		}
	}
	return strings.ToUpper(c), true
}

// Apply removes any client-supplied geo header, then sets the country of the
// client address when the database knows it.
func (g *Geo) Apply(h http.Header) {
	delete(h, CountryHeader)
	if !g.Enabled() {
		return
	}
	ip, ok := ClientIP(h)
	if !ok {
		return
	}
	if c, ok := g.Country(ip); ok {
		h.Set(CountryHeader, c)
	}
}

// ClientIP is the last X-Forwarded-For entry (across repeated headers), if
// it is an IP address.
func ClientIP(h http.Header) (netip.Addr, bool) {
	last := ""
	for _, v := range h.Values("X-Forwarded-For") {
		for e := range strings.SplitSeq(v, ",") {
			if e = strings.TrimSpace(e); e != "" {
				last = e
			}
		}
	}
	ip, err := netip.ParseAddr(last)
	return ip, err == nil
}
