// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package build is Ployd's builder (WP-05): the build key, and under it the
// queue scheduler (scheduler), build pods (pods), the in-pod driver
// (agent), build plans (plan), source tarballs (source), build logs (logs)
// and a small S3 client (objstore). cmd/ployd-build runs the scheduler;
// cmd/ployd-build-agent is the driver baked into the builder image.
package build

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"hash"
	"sort"
)

// KeyVersion prefixes every build key; bump it when the key's inputs change
// meaning, so old keys never match.
const KeyVersion = "bk1"

// KeyInputs is everything a build's output depends on. Two builds with the
// same inputs produce the same release, so the second reuses the first's.
type KeyInputs struct {
	// Tree is the content hash of the project root and the workspace
	// packages it depends on (source.Snapshot.TreeHash). With the tarball
	// source this is a hash of the tarball's file contents, not a git tree
	// id: the same commit tree always gives the same value.
	Tree string
	// Config is the resolved build plan (plan.Plan), hashed as canonical
	// JSON.
	Config any
	// BuildEnv is the build-time env vars (name -> value). Values are
	// hashed, never stored in the key.
	BuildEnv map[string]string
	// NodeVersion is the Node.js major line the build runs on.
	NodeVersion string
	// BuilderVersion is the builder's version (the agent and the build-plan
	// generator; Railpack's version once server builds use it).
	BuilderVersion string
	// BaseImageDigest is the builder image's digest (or its reference when
	// the digest is not known).
	BaseImageDigest string
}

// Key returns the build key for in: "bk1-" and a SHA-256 over every input,
// each length-prefixed so no two different inputs collide by
// concatenation.
func Key(in KeyInputs) (string, error) {
	h := sha256.New()
	field := func(name string, v []byte) {
		writeField(h, []byte(name))
		writeField(h, v)
	}
	cfg, err := json.Marshal(in.Config) // map keys are sorted: canonical
	if err != nil {
		return "", err
	}
	field("tree", []byte(in.Tree))
	field("config", cfg)
	names := make([]string, 0, len(in.BuildEnv))
	for k := range in.BuildEnv {
		names = append(names, k)
	}
	sort.Strings(names)
	env := sha256.New()
	for _, k := range names {
		sum := sha256.Sum256([]byte(in.BuildEnv[k]))
		writeField(env, []byte(k))
		writeField(env, sum[:])
	}
	field("build-env", env.Sum(nil))
	field("node", []byte(in.NodeVersion))
	field("builder", []byte(in.BuilderVersion))
	field("base-image", []byte(in.BaseImageDigest))
	return KeyVersion + "-" + hex.EncodeToString(h.Sum(nil)), nil
}

func writeField(h hash.Hash, b []byte) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(b)))
	h.Write(n[:])
	h.Write(b)
}
