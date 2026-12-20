// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/http/httpguts"

	pb "github.com/thebluefowl/ployd/internal/edge/v1"
)

// Cache-Control values the edge sets by default.
const (
	immutableCache  = "public, max-age=31536000, immutable"
	noCache         = "no-cache"
	revalidateCache = "public, max-age=0, must-revalidate"
)

// Header values shared by every response, so the hot path does not allocate
// them. The server only reads these slices; setting a header replaces the
// slice, so nothing ever writes into one.
var (
	hdrImmutable  = []string{immutableCache}
	hdrNoCache    = []string{noCache}
	hdrRevalidate = []string{revalidateCache}
	hdrNoStore    = []string{"no-store"}
	hdrVary       = []string{"Accept-Encoding"}
	hdrText       = []string{"text/plain; charset=utf-8"}
	hdrJS         = []string{"text/javascript; charset=utf-8"}
	hdrAllow      = []string{"GET, HEAD"}
	hdrRetry5     = []string{"5"}
)

// Edge answers requests: the shared state of every one.
//
// /__ployd/* is answered here and nowhere else: it is matched before any
// rule, so no rewrite can forward it to an app or a proxy target.
type Edge struct {
	Routes  *Routes
	Content *Content
	Metrics *Metrics
	// Proxy forwards rewrites to external URLs; nil without an egress
	// guard, which makes such a rewrite a 502.
	Proxy *Proxy
	// Traffic counts requests per environment for the Traffic report.
	Traffic Traffic
	// Wake holds requests for sleeping previews (single-flight wakes).
	Wake *Waker
	// Upstream forwards to server-app previews' Services.
	Upstream *Upstream

	stop      context.CancelFunc
	persisted <-chan struct{} // closed when the route persister has stopped
}

// ServeHTTP answers one request.
func (e *Edge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	status := e.dispatch(w, r)
	secs := time.Since(start).Seconds()
	e.Metrics.observe(status, secs)
	if route := e.Routes.Current().Get(NormalizeHost(r.Host)); route != nil {
		e.Metrics.observeEnv(route.EnvironmentId, status, secs)
	}
}

func text(w http.ResponseWriter, status int, body string) int {
	h := w.Header()
	h["Content-Type"] = hdrText
	h["Cache-Control"] = hdrNoStore
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
	return status
}

func empty(w http.ResponseWriter, status int) int {
	w.WriteHeader(status)
	return status
}

// requestPaths returns the path as sent (patterns match against it) and
// percent-decoded (files are looked up by it); ok is false when the decoded
// path is not UTF-8.
func requestPaths(r *http.Request) (raw, path string, ok bool) {
	raw = r.RequestURI
	if strings.HasPrefix(raw, "/") {
		if i := strings.IndexByte(raw, '?'); i >= 0 {
			raw = raw[:i]
		}
	} else if raw = r.URL.EscapedPath(); raw == "" {
		raw = "/"
	}
	path = percentDecode(raw)
	return raw, path, utf8.ValidString(path)
}

// percentDecode decodes %XX escapes, leaving malformed ones as they are.
func percentDecode(s string) string {
	if strings.IndexByte(s, '%') < 0 {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			hi, ok1 := unhex(s[i+1])
			lo, ok2 := unhex(s[i+2])
			if ok1 && ok2 {
				b.WriteByte(hi<<4 | lo)
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func unhex(c byte) (byte, bool) {
	switch {
	case '0' <= c && c <= '9':
		return c - '0', true
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10, true
	case 'A' <= c && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

func (e *Edge) dispatch(w http.ResponseWriter, r *http.Request) int {
	host := NormalizeHost(r.Host)
	table := e.Routes.Current()
	route := table.Get(host)
	if route == nil {
		return text(w, http.StatusNotFound, "No app is deployed at this address.\n")
	}
	raw, path, ok := requestPaths(r)
	if !ok {
		return text(w, http.StatusBadRequest, "Bad request\n")
	}
	if protected(route) {
		// Shared caches must not keep a protected preview's responses.
		w = &privateWriter{ResponseWriter: w}
	}
	if raw == "/__ployd" || strings.HasPrefix(raw, "/__ployd/") {
		return e.internal(w, r, host, route, table, raw)
	}
	if status, denied := e.checkAccess(w, r, host, route, table); denied {
		return status
	}
	// Only requests that passed the access check count as activity.
	if route.EnvironmentId != "" {
		e.Traffic.Request(route.EnvironmentId)
	}
	switch t := route.Target.(type) {
	case *pb.Route_Spa:
		return e.spa(w, r, route, raw, path)
	case *pb.Route_Server:
		// A protected production app is routed here whole (the operator
		// sends it through the edge), so proxy it like a preview.
		if route.Kind == pb.EnvironmentKind_ENVIRONMENT_KIND_PREVIEW || protected(route) {
			return e.serverPreview(w, r, route, t.Server, table, raw, path)
		}
		return e.serverStatic(w, r, t.Server, raw, path)
	}
	return text(w, http.StatusNotFound, "No app is deployed at this address.\n")
}

func protected(r *pb.Route) bool { return r.GetProtection().GetEnabled() }

// privateWriter turns a public Cache-Control into a private one as the
// header is sent.
type privateWriter struct{ http.ResponseWriter }

func (p *privateWriter) WriteHeader(status int) {
	h := p.Header()
	if rest, ok := strings.CutPrefix(h.Get("Cache-Control"), "public"); ok {
		h.Set("Cache-Control", "private"+rest)
	}
	p.ResponseWriter.WriteHeader(status)
}

// Unwrap lets http.ResponseController reach the real writer.
func (p *privateWriter) Unwrap() http.ResponseWriter { return p.ResponseWriter }

func unixNow() int64 { return time.Now().Unix() }

// checkAccess lets a visitor through to an unprotected route, or to a
// protected one holding a valid access cookie. Otherwise it answers (a
// sign-in redirect, or a 401 when there is none to go to) and denied is
// true.
func (e *Edge) checkAccess(w http.ResponseWriter, r *http.Request, host string, route *pb.Route, table *RouteTable) (status int, denied bool) {
	if !protected(route) {
		return 0, false
	}
	team := route.Protection.TeamId
	for _, c := range r.Header.Values("Cookie") {
		if tok, ok := cookieValue(c, accessCookie); ok {
			if _, err := verifyToken(tok, table.AccessKeys, host, team, unixNow()); err == nil {
				return 0, false
			}
		}
	}
	auth := table.Settings.GetAuthUrl()
	if auth == "" {
		return text(w, http.StatusUnauthorized, "This preview is private. Sign in to Ployd or use a share link.\n"), true
	}
	sep := "?"
	if strings.Contains(auth, "?") {
		sep = "&"
	}
	loc := auth + sep + "host=" + queryEscape(host) + "&return=" + queryEscape(pathAndQuery(r))
	h := w.Header()
	if httpguts.ValidHeaderFieldValue(loc) {
		h["Location"] = []string{loc}
	}
	h["Cache-Control"] = hdrNoStore
	return empty(w, http.StatusFound), true
}

// queryEscape percent-encodes the characters that would end or change a
// query value we build (everything the Rust edge's QUERY set does).
func queryEscape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= 0x7f || strings.IndexByte(` "#%&+<=>?`, c) >= 0 {
			fmt.Fprintf(&b, "%%%02X", c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func (e *Edge) internal(w http.ResponseWriter, r *http.Request, host string, route *pb.Route, table *RouteTable, path string) int {
	if path == "/__ployd/auth" {
		return e.authCallback(w, r, host, route, table)
	}
	if status, denied := e.checkAccess(w, r, host, route, table); denied {
		return status
	}
	if path == "/__ployd/env.js" && isRead(r.Method) {
		keys := ManifestKeys(route)
		if len(keys) == 0 {
			return text(w, http.StatusNotFound, "Not found\n")
		}
		m, err := e.Content.Manifest(r.Context(), keys[0])
		if err != nil {
			return unavailable(w, err)
		}
		if m.publicEnv() == nil {
			return text(w, http.StatusNotFound, "Not found\n")
		}
		etag := `"env-` + m.envTag + `"`
		h := w.Header()
		h["Cache-Control"] = hdrNoCache
		h["Etag"] = []string{etag}
		if ifNoneMatch(r.Header, etag) {
			return empty(w, http.StatusNotModified)
		}
		h["Content-Type"] = hdrJS
		h["Content-Length"] = []string{strconv.Itoa(len(m.envJS))}
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = io.WriteString(w, m.envJS)
		}
		return http.StatusOK
	}
	return text(w, http.StatusNotFound, "Not found\n")
}

// authCallback is `/__ployd/auth?token=..&return=/path`: a sign-in redirect
// from ployd-api or a share link. It sets the access cookie for this
// hostname.
func (e *Edge) authCallback(w http.ResponseWriter, r *http.Request, host string, route *pb.Route, table *RouteTable) int {
	q := queryPairs(r.URL.RawQuery)
	token := q["token"]
	now := unixNow()
	exp, err := verifyToken(token, table.AccessKeys, host, route.GetProtection().GetTeamId(), now)
	if err != nil {
		log.Printf("access token refused for %q: %v", host, err) //nolint:gosec // quoted
		return text(w, http.StatusForbidden, "This link is not valid or has expired.\n")
	}
	ret, ok := q["return"]
	if !ok {
		ret = "/"
	}
	// A return that needed cleaning was an attempt to leave the host.
	if l := localLocation(ret); l != ret || !strings.HasPrefix(ret, "/") {
		ret = "/"
	}
	h := w.Header()
	if httpguts.ValidHeaderFieldValue(ret) {
		h["Location"] = []string{ret}
	}
	cookie := fmt.Sprintf("%s=%s; Path=/; Max-Age=%d; HttpOnly; Secure; SameSite=Lax", accessCookie, token, exp-now)
	if httpguts.ValidHeaderFieldValue(cookie) {
		h["Set-Cookie"] = []string{cookie}
	}
	h["Cache-Control"] = hdrNoStore
	return empty(w, http.StatusFound)
}

// queryPairs splits a query string into decoded pairs; a later duplicate
// wins and a pair with an empty name is dropped.
func queryPairs(q string) map[string]string {
	out := map[string]string{}
	for kv := range strings.SplitSeq(q, "&") {
		k, v, _ := strings.Cut(kv, "=")
		if k == "" {
			continue
		}
		dec := func(s string) string {
			return strings.ToValidUTF8(percentDecode(strings.ReplaceAll(s, "+", " ")), "\uFFFD")
		}
		out[dec(k)] = dec(v)
	}
	return out
}

func (e *Edge) spa(w http.ResponseWriter, r *http.Request, route *pb.Route, raw, path string) int {
	ctx := r.Context()
	keys := ManifestKeys(route)
	m, err := e.Content.Manifest(ctx, keys[0])
	if err != nil {
		return unavailable(w, err)
	}
	var buf [4]param
	query, hasQuery := r.URL.RawQuery, r.URL.RawQuery != "" || r.URL.ForceQuery

	for i := range m.Redirects {
		rd := &m.Redirects[i]
		p, ok := matchPattern(rd.Source, raw, buf[:0])
		if !ok {
			continue
		}
		dest := substitute(rd.Destination, p)
		if hasQuery && !strings.Contains(dest, "?") {
			dest += "?" + query
		}
		if strings.HasPrefix(dest, "/") || strings.HasPrefix(dest, `\`) {
			dest = localLocation(dest)
		}
		status := int(rd.Status)
		if status < 300 || status > 399 {
			status = http.StatusFound
		}
		h := w.Header()
		if httpguts.ValidHeaderFieldValue(dest) {
			h["Location"] = []string{dest}
		}
		applyRules(m, raw, h)
		return empty(w, status)
	}

	for i := range m.Routes {
		rw := &m.Routes[i]
		p, ok := matchPattern(rw.Source, raw, buf[:0])
		if !ok {
			continue
		}
		dest := substitute(rw.Destination, p)
		if strings.HasPrefix(dest, "http://") || strings.HasPrefix(dest, "https://") {
			target := dest
			if hasQuery && !strings.Contains(dest, "?") {
				target = dest + "?" + query
			}
			if e.Proxy == nil {
				return text(w, http.StatusBadGateway, "Bad gateway\n")
			}
			e.Metrics.proxied.Inc()
			status := e.Proxy.Forward(w, r, target)
			if w.Header().Get("X-Ployd-Error") != "" {
				e.Metrics.proxyRefused.Inc()
			}
			return status
		}
		destPath, _, _ := strings.Cut(dest, "?")
		decoded := strings.ToValidUTF8(percentDecode(destPath), "\uFFFD")
		if !isRead(r.Method) {
			return methodNotAllowed(w)
		}
		if f := lookup(m, decoded); f != nil {
			return e.file(w, r, m, raw, decoded, f, http.StatusOK)
		}
		return e.notFound(w, r, m, raw)
	}

	if !isRead(r.Method) {
		return methodNotAllowed(w)
	}
	if f := lookup(m, path); f != nil {
		return e.file(w, r, m, raw, path, f, http.StatusOK)
	}
	// Version skew: a hashed asset an open tab asks for may only be in one
	// of the previous manifests of this environment.
	if isHashed(path) {
		for _, k := range keys[1:] {
			prev, err := e.Content.Manifest(ctx, k)
			if err != nil {
				continue
			}
			if f := prev.Files[path]; f != nil && !strings.HasPrefix(f.ContentType, "text/html") {
				return e.file(w, r, m, raw, path, f, http.StatusOK)
			}
		}
	}
	if m.Fallback != "" && !hasExtension(path) {
		if f := m.Files[m.Fallback]; f != nil {
			return e.file(w, r, m, raw, m.Fallback, f, http.StatusOK)
		}
	}
	return e.notFound(w, r, m, raw)
}

// serverStatic serves a server app's static mounts (Next.js _next/static
// and public/, uploaded by ployd-sync). The Gateway sends only these paths
// here; the pods serve everything else. A mount whose prefix ends in `/` is
// a directory, any other is one file.
func (e *Edge) serverStatic(w http.ResponseWriter, r *http.Request, t *pb.ServerTarget, raw, path string) int {
	mount := staticMount(t, path)
	if mount == nil {
		return text(w, http.StatusNotFound, "This path is served by the app, not the edge.\n")
	}
	if !isRead(r.Method) {
		return methodNotAllowed(w)
	}
	m, err := e.Content.Manifest(r.Context(), mount.ManifestKey)
	if err != nil {
		return unavailable(w, err)
	}
	if f := m.Files[path]; f != nil {
		return e.file(w, r, m, raw, path, f, http.StatusOK)
	}
	return text(w, http.StatusNotFound, "Not found\n")
}

func (e *Edge) notFound(w http.ResponseWriter, r *http.Request, m *Manifest, raw string) int {
	if f := m.Files["/404.html"]; f != nil {
		return e.file(w, r, m, raw, "/404.html", f, http.StatusNotFound)
	}
	return text(w, http.StatusNotFound, "Not found\n")
}

// file answers with f's bytes: cache headers, ETag, a 304 when the client
// has it, and the best precompressed variant it accepts.
func (e *Edge) file(w http.ResponseWriter, r *http.Request, m *Manifest, raw, served string, f *FileEntry, status int) int {
	isHTML := strings.HasPrefix(f.ContentType, "text/html")
	var env map[string]string
	if isHTML {
		env = m.publicEnv()
	}
	etag := f.etag
	if env != nil {
		etag = `"` + f.Hash + "-" + m.envTag + `"`
	}
	negotiated := env == nil && len(f.Encodings) > 0

	if status == http.StatusOK && ifNoneMatch(r.Header, etag) {
		fileHeaders(w.Header(), m, raw, served, f, etag, isHTML, negotiated)
		return empty(w, http.StatusNotModified)
	}
	hash, size, encoding := f.Hash, f.Size, ""
	if negotiated {
		if enc := pickEncoding(r.Header, f); enc != nil {
			hash, size, encoding = enc.Hash, enc.Size, enc.Encoding
		}
	}
	// HEAD is answered from the manifest, except HTML whose length changes
	// with the injected env.
	var body []byte
	length := size
	if r.Method != http.MethodHead || env != nil {
		b, err := e.Content.Blob(r.Context(), hash)
		if err != nil {
			return unavailable(w, err)
		}
		if env != nil {
			b = injectEnv(b)
		}
		body, length = b, uint64(len(b))
	}
	h := w.Header()
	fileHeaders(h, m, raw, served, f, etag, isHTML, negotiated)
	if encoding != "" && httpguts.ValidHeaderFieldValue(encoding) {
		h["Content-Encoding"] = []string{encoding}
	}
	h["Content-Length"] = []string{strconv.FormatUint(length, 10)}
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
	return status
}

// fileHeaders sets the headers every answer about f carries; the manifest's
// header rules come last and win.
func fileHeaders(h http.Header, m *Manifest, raw, served string, f *FileEntry, etag string, isHTML, negotiated bool) {
	switch {
	case isHTML:
		h["Cache-Control"] = hdrNoCache
	case isHashed(served):
		h["Cache-Control"] = hdrImmutable
	default:
		h["Cache-Control"] = hdrRevalidate
	}
	h["Etag"] = []string{etag}
	if negotiated {
		h["Vary"] = hdrVary
	}
	if httpguts.ValidHeaderFieldValue(f.ContentType) {
		h["Content-Type"] = []string{f.ContentType}
	}
	applyRules(m, raw, h)
}

func isRead(method string) bool { return method == http.MethodGet || method == http.MethodHead }

func methodNotAllowed(w http.ResponseWriter) int {
	w.Header()["Allow"] = hdrAllow
	return text(w, http.StatusMethodNotAllowed, "Method not allowed\n")
}

func unavailable(w http.ResponseWriter, err error) int {
	log.Printf("serving: %v", err)
	w.Header()["Retry-After"] = hdrRetry5
	return text(w, http.StatusServiceUnavailable, "This app is temporarily unavailable.\n")
}

// localLocation returns a Location that stays on this host: control
// characters (browsers drop tabs and newlines) are removed and leading
// slashes and backslashes collapse to one, so it can never read as `//host`.
func localLocation(s string) string {
	clean := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	if len(clean) > 0 && (clean[0] == '/' || clean[0] == '\\') {
		return "/" + strings.TrimLeft(clean[1:], `/\`)
	}
	return clean
}

// isHashed reports whether path names a content-hashed (immutable) asset:
// under the build-asset directories, or with a hash-like segment in the file
// name (`app.3f9a1c7e.js`, `index-DiewCmv4.css`).
func isHashed(path string) bool {
	if strings.HasPrefix(path, "/assets/") || strings.HasPrefix(path, "/_next/static/") {
		return true
	}
	name := path[strings.LastIndexByte(path, '/')+1:]
	for len(name) > 0 {
		seg := name
		if i := strings.IndexAny(name, ".-_"); i >= 0 {
			seg, name = name[:i], name[i+1:]
		} else {
			name = ""
		}
		if hashLike(seg) {
			return true
		}
	}
	return false
}

func hashLike(seg string) bool {
	if len(seg) < 8 {
		return false
	}
	digit, alpha := false, false
	for i := 0; i < len(seg); i++ {
		switch c := seg[i]; {
		case '0' <= c && c <= '9':
			digit = true
		case 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z':
			alpha = true
		default:
			return false
		}
	}
	return digit && alpha
}

func hasExtension(path string) bool {
	return strings.Contains(path[strings.LastIndexByte(path, '/')+1:], ".")
}

func lookup(m *Manifest, path string) *FileEntry {
	if f := m.Files[path]; f != nil {
		return f
	}
	if strings.HasSuffix(path, "/") {
		return m.Files[path+"index.html"]
	}
	if !hasExtension(path) {
		return m.Files[path+"/index.html"]
	}
	return nil
}

// applyRules sets the headers of every rule whose pattern matches; later
// rules win.
func applyRules(m *Manifest, path string, h http.Header) {
	for i := range m.Headers {
		rule := &m.Headers[i]
		if _, ok := matchPattern(rule.Source, path, nil); !ok {
			continue
		}
		for _, p := range rule.pairs {
			h.Set(p.name, p.value)
		}
	}
}

func ifNoneMatch(h http.Header, etag string) bool {
	for _, v := range h["If-None-Match"] {
		for tag := range strings.SplitSeq(v, ",") {
			tag = strings.TrimSpace(tag)
			for strings.HasPrefix(tag, "W/") {
				tag = tag[2:]
			}
			if tag == "*" || tag == etag {
				return true
			}
		}
	}
	return false
}

type accepted struct {
	name string
	q    float32
}

// pickEncoding returns the best precompressed variant the client accepts:
// highest q, then br, zstd, gzip. nil means identity.
func pickEncoding(h http.Header, f *FileEntry) *Encoding {
	var buf [8]accepted
	acc := buf[:0]
	for _, v := range h["Accept-Encoding"] {
		for item := range strings.SplitSeq(v, ",") {
			parts := strings.Split(item, ";")
			name := asciiLower(strings.TrimSpace(parts[0]))
			q := float32(1)
			for _, p := range parts[1:] {
				if qv, ok := strings.CutPrefix(strings.TrimSpace(p), "q="); ok {
					x, err := strconv.ParseFloat(strings.TrimSpace(qv), 32)
					if err != nil {
						x = 0
					}
					q = float32(x)
				}
			}
			if name != "" {
				acc = append(acc, accepted{name, q})
			}
		}
	}
	if len(acc) == 0 {
		return nil
	}
	qOf := func(enc string) float32 {
		star := float32(0)
		hasStar := false
		for _, a := range acc {
			if a.name == enc {
				return a.q
			}
			if a.name == "*" && !hasStar {
				star, hasStar = a.q, true
			}
		}
		return star
	}
	rank := func(e string) int {
		switch e {
		case "br":
			return 3
		case "zstd":
			return 2
		case "gzip":
			return 1
		}
		return 0
	}
	var best *Encoding
	for i := range f.Encodings {
		e := &f.Encodings[i]
		if rank(e.Encoding) == 0 || qOf(e.Encoding) <= 0 {
			continue
		}
		// >= so the last of equals wins, as the Rust max_by does.
		if best == nil || qOf(e.Encoding) > qOf(best.Encoding) ||
			qOf(e.Encoding) == qOf(best.Encoding) && rank(e.Encoding) >= rank(best.Encoding) {
			best = e
		}
	}
	return best
}

func shortHash(b []byte) string { return blobHash(b)[:16] }

// envJS is `/__ployd/env.js`: the runtime-public env as
// `window.__PLOYD_ENV__`. `<` is escaped so the JSON can never close a
// script element. The JSON is written as serde_json writes it (keys sorted;
// only quotes, backslashes and control characters escaped), so the bytes,
// and the ETags made from them, match the Rust edge's.
func envJS(env map[string]string) string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("window.__PLOYD_ENV__ = Object.freeze({")
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		writeJSONString(&b, k)
		b.WriteByte(':')
		writeJSONString(&b, env[k])
	}
	b.WriteString("});\n")
	return b.String()
}

func writeJSONString(b *strings.Builder, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\f':
			b.WriteString(`\f`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20:
			fmt.Fprintf(b, `\u%04x`, r)
		case r == '<':
			b.WriteString(`\u003c`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
}

const envTag = `<script src="/__ployd/env.js"></script>`

// injectEnv adds the env.js script tag to an HTML document: right after
// `<head ...>`, else before the first `<script`, else at the start, so it
// runs before the app's own scripts.
func injectEnv(html []byte) []byte {
	lower := bytes.Clone(html)
	for i, c := range lower {
		if 'A' <= c && c <= 'Z' {
			lower[i] = c + 'a' - 'A'
		}
	}
	at := 0
	if i := headEnd(lower); i >= 0 {
		at = i
	} else if i := bytes.Index(lower, []byte("<script")); i >= 0 {
		at = i
	}
	out := make([]byte, 0, len(html)+len(envTag))
	out = append(out, html[:at]...)
	out = append(out, envTag...)
	return append(out, html[at:]...)
}

// headEnd is the offset just past the first `<head>` or `<head ...>` tag
// (not `<header>`), or -1.
func headEnd(lower []byte) int {
	i := bytes.Index(lower, []byte("<head"))
	if i < 0 || i+5 >= len(lower) {
		return -1
	}
	if next := lower[i+5]; next != '>' && !isASCIISpace(next) {
		return -1
	}
	j := bytes.IndexByte(lower[i:], '>')
	if j < 0 {
		return -1
	}
	return i + j + 1
}

func isASCIISpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\f' || c == '\r'
}

// staticMount is the static mount of a server target serving path: the
// longest directory prefix (ending in `/`) or an exact file.
func staticMount(t *pb.ServerTarget, path string) *pb.StaticMount {
	var best *pb.StaticMount
	for _, m := range t.StaticMounts {
		hit := path == m.PathPrefix
		if strings.HasSuffix(m.PathPrefix, "/") {
			hit = strings.HasPrefix(path, m.PathPrefix)
		}
		if hit && (best == nil || len(m.PathPrefix) >= len(best.PathPrefix)) {
			best = m
		}
	}
	return best
}

// serverPreview is a server-app preview (WP-14): the Gateway sends its
// every request here. Static mounts come from object storage; everything
// else goes to the preview's Service, waking it first when it sleeps.
func (e *Edge) serverPreview(w http.ResponseWriter, r *http.Request, route *pb.Route, t *pb.ServerTarget, table *RouteTable, raw, path string) int {
	if staticMount(t, path) != nil {
		return e.serverStatic(w, r, t, raw, path)
	}
	env := route.EnvironmentId
	// In flight until the body is sent (a stream counts while it is open).
	defer e.Traffic.Start(env)()
	switch t.State {
	case pb.ServerState_SERVER_STATE_QUEUED:
		return queuedPage(w, 0)
	case pb.ServerState_SERVER_STATE_SLEEPING, pb.ServerState_SERVER_STATE_WAKING:
		if !e.Wake.RecentlyAwake(env) {
			return e.hold(w, r, route, t, table)
		}
	}
	return e.forward(w, r, t, false)
}

// hold holds r while the preview wakes, then forwards it.
func (e *Edge) hold(w http.ResponseWriter, r *http.Request, route *pb.Route, t *pb.ServerTarget, table *RouteTable) int {
	release, ok := e.Wake.Hold()
	if !ok {
		log.Printf("wake queue full (%d held): refusing a request for %s", e.Wake.Limit(), route.Hostname)
		return busyPage(w)
	}
	timeout := defaultWakeTimeout
	if n := table.Settings.GetWakeTimeoutSeconds(); n != 0 {
		timeout = time.Duration(n) * time.Second
	}
	target := wakeTarget{environmentID: route.EnvironmentId, hostname: NormalizeHost(route.Hostname)}
	if host, port, ok := serviceOf(t); ok {
		target.service = net.JoinHostPort(host, strconv.Itoa(int(port)))
	}
	f := e.Wake.Join(e.Routes, target, timeout)
	o := e.Wake.Wait(r.Context(), f, timeout)
	release()
	if r.Context().Err() != nil {
		return 499 // the client left; nothing to send
	}
	switch {
	case o == nil:
		return startingPage(w)
	case o.Kind == outcomeReady:
		return e.forward(w, r, t, true)
	case o.Kind == outcomeQueued:
		return queuedPage(w, o.Position)
	default:
		log.Printf("wake of %s failed: %s", route.Hostname, o.Message)
		return failedPage(w, o.Message)
	}
}

func (e *Edge) forward(w http.ResponseWriter, r *http.Request, t *pb.ServerTarget, retry bool) int {
	host, port, ok := serviceOf(t)
	if !ok {
		return text(w, http.StatusBadGateway, "Bad gateway\n")
	}
	timeout := defaultUpstreamTimeout
	if n := t.RouteTimeoutSeconds; n != 0 {
		timeout = time.Duration(n) * time.Second
	}
	e.Metrics.upstreamRequests.Inc()
	var geo *Geo
	if e.Proxy != nil {
		geo = e.Proxy.geo
	}
	return e.Upstream.Forward(w, r, host, port, timeout, retry, geo)
}

// serviceOf is the preview's Service (host, port); port 80 when unset.
func serviceOf(t *pb.ServerTarget) (host string, port uint16, ok bool) {
	if t.ServiceHost == "" {
		return "", 0, false
	}
	port = 80
	if t.ServicePort != 0 && t.ServicePort <= 65535 {
		port = uint16(t.ServicePort)
	}
	return t.ServiceHost, port, true
}

func htmlPage(w http.ResponseWriter, status int, retryAfter, body string) int {
	h := w.Header()
	h["Content-Type"] = []string{"text/html; charset=utf-8"}
	h["Cache-Control"] = hdrNoStore
	h["Retry-After"] = []string{retryAfter}
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
	return status
}

func page(title string, refresh int, msg string) string {
	return fmt.Sprintf(`<!doctype html><html><head><meta charset="utf-8"><meta http-equiv="refresh" content="%d">`+
		`<meta name="viewport" content="width=device-width,initial-scale=1"><title>%s</title>`+
		`<style>body{font:16px system-ui,sans-serif;max-width:32rem;margin:20vh auto;padding:0 1rem;color:#222}`+
		`p{color:#555}</style></head><body><h1>%s</h1><p>%s</p></body></html>`+"\n", refresh, title, title, msg)
}

var htmlEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")

// queuedPage is the "Preview queued" page: the install's preview cap is
// full.
func queuedPage(w http.ResponseWriter, position uint32) int {
	pos := ""
	if position > 0 {
		pos = fmt.Sprintf(" It is number %d in the queue.", position)
	}
	return htmlPage(w, http.StatusServiceUnavailable, "10", page("Preview queued", 10,
		"Every preview slot on this Ployd install is in use. This preview starts as soon as one frees up."+pos+
			" This page refreshes by itself."))
}

// busyPage: the hold queue of this replica is full.
func busyPage(w http.ResponseWriter) int {
	return htmlPage(w, http.StatusServiceUnavailable, "5", page("Preview starting", 5,
		"This preview is starting and too many requests are waiting for it. This page refreshes by itself."))
}

// startingPage: the wake did not finish within the wake timeout.
func startingPage(w http.ResponseWriter) int {
	return htmlPage(w, http.StatusGatewayTimeout, "5", page("Preview starting", 5,
		"This preview is taking longer than usual to start. This page refreshes by itself."))
}

func failedPage(w http.ResponseWriter, msg string) int {
	detail := ""
	if msg != "" {
		detail = " (" + htmlEscaper.Replace(msg) + ")"
	}
	return htmlPage(w, http.StatusServiceUnavailable, "30", page("Preview unavailable", 30,
		"This preview cannot be started"+detail+"."))
}
