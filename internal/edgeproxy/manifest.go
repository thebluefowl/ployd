// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"fmt"
	"sort"
	"strings"

	"golang.org/x/net/http/httpguts"
)

// Encoding is one precompressed variant of a file.
type Encoding struct {
	Encoding string
	Hash     string
	Size     uint64
}

// FileEntry is one file of a release.
type FileEntry struct {
	Hash        string
	Size        uint64
	ContentType string
	Encodings   []Encoding

	// etag is the quoted hash, built once at parse time.
	etag string
}

// Rewrite maps a source pattern to a destination.
type Rewrite struct {
	Source      string
	Destination string
}

// Redirect maps a source pattern to a destination with a status.
type Redirect struct {
	Source      string
	Destination string
	Status      uint16
}

// HeaderRule sets headers on every path its source matches.
type HeaderRule struct {
	Source  string
	Headers map[string]string

	// pairs is Headers, sorted by name and with invalid entries dropped,
	// so applying a rule is deterministic and allocation-free.
	pairs []headerPair
}

type headerPair struct{ name, value string }

// Manifest is the SPA release manifest as the edge reads it
// (contracts/manifest.schema.json). The reader ignores unknown fields: the
// contract only ever gains optional fields. These types duplicate the
// writer's on purpose, so the edge does not pull in the upload stack.
type Manifest struct {
	Version   uint32
	ReleaseID string
	Files     map[string]*FileEntry
	Routes    []Rewrite
	Headers   []HeaderRule
	Redirects []Redirect
	// Fallback is "" when the manifest has none (null in JSON).
	Fallback  string
	PublicEnv map[string]string

	// Derived once at parse time: the env.js body and the short hash that
	// tags HTML ETags, when PublicEnv is non-empty.
	envJS  string
	envTag string
}

// ParseManifest decodes and validates a manifest exactly as strictly as the
// Rust edge's serde types do (see reader).
func ParseManifest(b []byte) (*Manifest, error) {
	r := newReader(b, "manifest")
	m := &Manifest{Files: map[string]*FileEntry{}}
	read(r, "version", true, &m.Version)
	read(r, "releaseId", true, &m.ReleaseID)
	if files := r.object("files", false, false); files != nil {
		for path, raw := range files.fields {
			f := files.element(path, 0, raw)
			e := &FileEntry{}
			read(f, "hash", true, &e.Hash)
			read(f, "size", true, &e.Size)
			read(f, "contentType", true, &e.ContentType)
			for i, raw := range f.list("encodings", false) {
				er := f.element("encodings", i, raw)
				var enc Encoding
				read(er, "encoding", true, &enc.Encoding)
				read(er, "hash", true, &enc.Hash)
				read(er, "size", true, &enc.Size)
				e.Encodings = append(e.Encodings, enc)
			}
			e.etag = `"` + e.Hash + `"`
			m.Files[path] = e
		}
	}
	for i, raw := range r.list("routes", false) {
		x := r.element("routes", i, raw)
		var v Rewrite
		read(x, "source", true, &v.Source)
		read(x, "destination", true, &v.Destination)
		m.Routes = append(m.Routes, v)
	}
	for i, raw := range r.list("headers", false) {
		x := r.element("headers", i, raw)
		var v HeaderRule
		read(x, "source", true, &v.Source)
		read(x, "headers", true, &v.Headers)
		for k, val := range v.Headers {
			if httpguts.ValidHeaderFieldName(k) && httpguts.ValidHeaderFieldValue(val) {
				v.pairs = append(v.pairs, headerPair{k, val})
			}
		}
		sort.Slice(v.pairs, func(a, b int) bool { return v.pairs[a].name < v.pairs[b].name })
		m.Headers = append(m.Headers, v)
	}
	for i, raw := range r.list("redirects", false) {
		x := r.element("redirects", i, raw)
		var v Redirect
		read(x, "source", true, &v.Source)
		read(x, "destination", true, &v.Destination)
		read(x, "status", true, &v.Status)
		m.Redirects = append(m.Redirects, v)
	}
	readOpt(r, "fallback", &m.Fallback)
	readOpt(r, "publicEnv", &m.PublicEnv)
	if r.err() != nil {
		return nil, r.err()
	}
	if m.Version != 1 {
		return nil, fmt.Errorf("manifest version %d is not supported", m.Version)
	}
	if len(m.PublicEnv) > 0 {
		m.envJS = envJS(m.PublicEnv)
		m.envTag = shortHash([]byte(m.envJS))
	}
	return m, nil
}

// publicEnv is the runtime-public env, only when non-empty (opt-in).
func (m *Manifest) publicEnv() map[string]string {
	if len(m.PublicEnv) == 0 {
		return nil
	}
	return m.PublicEnv
}

// param is one named capture of a pattern match; `splat` holds what `*`
// matched.
type param struct{ name, value string }

// cutSeg splits the first '/'-separated segment off s; more is false when s
// was the last segment.
func cutSeg(s string) (seg, rest string, more bool) {
	if i := strings.IndexByte(s, '/'); i >= 0 {
		return s[:i], s[i+1:], true
	}
	return s, "", false
}

// matchPattern matches path against a manifest pattern: literal segments,
// `:name` for one non-empty segment, `*` as the last segment for the rest
// (possibly empty), captured as `splat`. Captures are appended to buf, so a
// caller with a small stack buffer allocates nothing.
func matchPattern(pattern, path string, buf []param) ([]param, bool) {
	pat := strings.TrimLeft(pattern, "/")
	seg := strings.TrimLeft(path, "/")
	segDone := false
	params := buf
	for {
		p, pRest, pMore := cutSeg(pat)
		if p == "*" && !pMore {
			rest := ""
			if !segDone {
				rest = seg
			}
			return append(params, param{"splat", rest}), true
		}
		if segDone {
			return nil, false
		}
		s, sRest, sMore := cutSeg(seg)
		if name, ok := strings.CutPrefix(p, ":"); ok {
			if s == "" {
				return nil, false
			}
			params = append(params, param{name, s})
		} else if p != s {
			return nil, false
		}
		if !pMore {
			return params, !sMore
		}
		pat, seg, segDone = pRest, sRest, !sMore
	}
}

// substitute replaces `:name` and `:splat` in dest with the captured
// values. Longer names go first so `:id` does not eat `:identity`.
func substitute(dest string, params []param) string {
	sorted := append([]param(nil), params...)
	sort.SliceStable(sorted, func(a, b int) bool { return len(sorted[a].name) > len(sorted[b].name) })
	for _, p := range sorted {
		dest = strings.ReplaceAll(dest, ":"+p.name, p.value)
	}
	return dest
}
