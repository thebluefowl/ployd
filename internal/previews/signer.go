// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package previews

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/thebluefowl/ployd/internal/db"
	edgev1 "github.com/thebluefowl/ployd/internal/edge/v1"
)

// Signer signs preview access tokens in the format ployd-edge checks
// (crates/ployd-edge/src/access.rs):
//
//	token   = "v1." key_id "." base64url(payload) "." base64url(signature)
//	payload = {"h": "<hostname>", "exp": <unix seconds>, "t": "<team id>"}
//
// The same token is the access cookie after a sign-in and a share link.
type Signer struct {
	keyID string
	key   ed25519.PrivateKey
}

// NewSigner returns a signer for an Ed25519 seed (32 bytes).
func NewSigner(keyID string, seed []byte) (*Signer, error) {
	if len(seed) != ed25519.SeedSize {
		return nil, errors.New("previews: signing key seed must be 32 bytes")
	}
	if keyID == "" || strings.Contains(keyID, ".") {
		return nil, errors.New("previews: bad signing key id")
	}
	return &Signer{keyID: keyID, key: ed25519.NewKeyFromSeed(seed)}, nil
}

// LoadSigner reads (or creates, the first time) the install's signing key
// from Postgres. It needs the install key.
func LoadSigner(ctx context.Context, store *db.Store) (*Signer, error) {
	id, seed, err := store.PreviewSigningKey(ctx, func() ([]byte, error) {
		b := make([]byte, ed25519.SeedSize)
		_, err := rand.Read(b)
		return b, err
	})
	if err != nil {
		return nil, err
	}
	return NewSigner(id, seed)
}

// Token signs access to hostname for team until exp.
func (s *Signer) Token(hostname, teamID string, exp time.Time) string {
	p := map[string]any{"h": strings.ToLower(hostname), "exp": exp.Unix()}
	if teamID != "" {
		p["t"] = teamID
	}
	b, _ := json.Marshal(p)
	head := "v1." + s.keyID + "." + base64.RawURLEncoding.EncodeToString(b)
	return head + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(s.key, []byte(head)))
}

// AccessKey is the public half for the edge's route snapshot.
func (s *Signer) AccessKey() *edgev1.AccessKey {
	return &edgev1.AccessKey{KeyId: s.keyID, PublicKey: s.key.Public().(ed25519.PublicKey)}
}

// Verify checks a token the way the edge does (for tests and for the API's
// own use); it returns the payload's hostname and team.
func (s *Signer) Verify(token string, now time.Time) (host, team string, err error) {
	parts := strings.Split(token, ".")
	if len(parts) != 4 || parts[0] != "v1" || parts[1] != s.keyID {
		return "", "", errors.New("malformed token")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[3])
	if err != nil || !ed25519.Verify(s.key.Public().(ed25519.PublicKey), []byte(strings.Join(parts[:3], ".")), sig) {
		return "", "", errors.New("bad signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", "", errors.New("bad payload")
	}
	var p struct {
		H   string `json:"h"`
		Exp int64  `json:"exp"`
		T   string `json:"t"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return "", "", errors.New("bad payload")
	}
	if p.Exp <= now.Unix() {
		return "", "", errors.New("expired")
	}
	return p.H, p.T, nil
}
