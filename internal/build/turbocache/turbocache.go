// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package turbocache serves the subset of the Turborepo remote-cache HTTP
// API that turbo uses (status, artifact PUT, GET and HEAD, events), per
// team, over the object store. A team's token is an HMAC of its id under
// the install key, so ployd-build keeps no per-team state and the token
// cannot be used for another team. Build pods get it as TURBO_TOKEN.
package turbocache

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"

	"github.com/thebluefowl/ployd/internal/build/objstore"
)

// MaxArtifact bounds one artifact (it is held in memory; larger ones are
// refused with 413 and turbo just rebuilds).
const MaxArtifact = 256 << 20

var (
	hashRE = regexp.MustCompile(`^[A-Za-z0-9]{1,128}$`)
	teamRE = regexp.MustCompile(`^team_[0-9a-z]{26}$`)
)

// Token is the team's cache token.
func Token(key []byte, team string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte("turbo-cache:" + team))
	return hex.EncodeToString(m.Sum(nil))
}

// ObjectKey is where team's artifact hash lives in the bucket.
func ObjectKey(team, hash string) string { return "turbo/" + team + "/" + hash }

// Handler serves /v8/artifacts. Every request needs "Authorization: Bearer
// <Token(key, team)>" and the team as turbo's teamId (or slug) parameter.
func Handler(store objstore.Store, key []byte) http.Handler {
	h := &handler{store: store, key: key}
	m := http.NewServeMux()
	m.HandleFunc("GET /v8/artifacts/status", h.auth(func(w http.ResponseWriter, _ *http.Request, _ string) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"enabled"}`)
	}))
	m.HandleFunc("POST /v8/artifacts/events", h.auth(func(w http.ResponseWriter, _ *http.Request, _ string) {
		w.WriteHeader(http.StatusOK)
	}))
	m.HandleFunc("PUT /v8/artifacts/{hash}", h.auth(h.put))
	m.HandleFunc("GET /v8/artifacts/{hash}", h.auth(h.get))
	return m
}

type handler struct {
	store objstore.Store
	key   []byte
}

func (h *handler) auth(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		team := r.URL.Query().Get("teamId")
		if team == "" {
			team = r.URL.Query().Get("slug")
		}
		got, ok := bearer(r)
		if !teamRE.MatchString(team) || !ok || !hmac.Equal([]byte(got), []byte(Token(h.key, team))) {
			http.Error(w, `{"code":"forbidden","message":"invalid cache token"}`, http.StatusForbidden)
			return
		}
		next(w, r, team)
	}
}

func bearer(r *http.Request) (string, bool) {
	v := r.Header.Get("Authorization")
	if len(v) > 7 && v[:7] == "Bearer " {
		return v[7:], true
	}
	return "", false
}

func (h *handler) put(w http.ResponseWriter, r *http.Request, team string) {
	hash := r.PathValue("hash")
	if !hashRE.MatchString(hash) {
		http.Error(w, "bad artifact hash", http.StatusBadRequest)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxArtifact))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			http.Error(w, "artifact too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "reading the artifact", http.StatusBadRequest)
		return
	}
	if err := h.store.Put(r.Context(), ObjectKey(team, hash), body, "application/octet-stream"); err != nil {
		http.Error(w, "storing the artifact", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_, _ = io.WriteString(w, `{"urls":[]}`)
}

// get answers GET with the artifact and HEAD with its headers (the object
// store has no cheaper head that also yields the size, so HEAD reads it).
func (h *handler) get(w http.ResponseWriter, r *http.Request, team string) {
	hash := r.PathValue("hash")
	if !hashRE.MatchString(hash) {
		http.Error(w, "bad artifact hash", http.StatusBadRequest)
		return
	}
	b, err := h.store.Get(r.Context(), ObjectKey(team, hash))
	if errors.Is(err, objstore.ErrNotFound) {
		http.Error(w, `{"code":"not_found","message":"artifact not found"}`, http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, "reading the artifact", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(b) //nolint:gosec // opaque artifact bytes served as octet-stream
}
