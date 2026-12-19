// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"strings"

	pb "github.com/thebluefowl/ployd/internal/edge/v1"
)

// Preview protection (decided D14: previews need a team member's session or
// a signed, expiring share link; a project may make its previews public).
//
// ployd-api signs access tokens with Ed25519 and the edge checks them
// offline against the AccessKeys in the route snapshot:
//
//	token   = "v1." key_id "." base64url(payload) "." base64url(signature)
//	payload = {"h": "<hostname>", "exp": <unix seconds>, "t": "<team id>"}
//	signed  = the bytes of  "v1." key_id "." base64url(payload)
//
// A token is valid for one hostname until exp, signed by a key whose
// not_after has not passed. t must equal the route's Protection.team_id.
// The same token serves as the access cookie (after a sign-in) and as a
// share link: both arrive at /__ployd/auth?token=.., which sets the
// __ployd_access cookie for the hostname and redirects to return (a path on
// the same hostname).

// accessCookie is the cookie that carries the token.
const accessCookie = "__ployd_access"

// Why a token was refused; the text is logged, not shown.
var (
	errMalformed = errors.New("malformed token")
	errUnknownKy = errors.New("unknown key")
	errKeyExpire = errors.New("key expired")
	errBadKey    = errors.New("bad key")
	errBadSig    = errors.New("bad signature")
	errBadPaylod = errors.New("bad payload")
	errWrongHost = errors.New("wrong hostname")
	errExpired   = errors.New("expired")
	errWrongTeam = errors.New("wrong team")
)

// verifyToken checks token for host (and team, when the route names one) at
// now (unix seconds) and returns the token's expiry when it is valid.
func verifyToken(token string, keys []*pb.AccessKey, host, team string, now int64) (int64, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 4 || parts[0] != "v1" {
		return 0, errMalformed
	}
	var key *pb.AccessKey
	for _, k := range keys {
		if k.KeyId == parts[1] {
			key = k
			break
		}
	}
	if key == nil {
		return 0, errUnknownKy
	}
	if na := key.NotAfter; na != nil && na.Seconds <= now {
		return 0, errKeyExpire
	}
	if len(key.PublicKey) != ed25519.PublicKeySize {
		return 0, errBadKey
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[3])
	if err != nil || len(sig) != ed25519.SignatureSize {
		return 0, errBadSig
	}
	signed := token[:len(token)-len(parts[3])-1]
	if !ed25519.Verify(key.PublicKey, []byte(signed), sig) {
		return 0, errBadSig
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return 0, errBadPaylod
	}
	r := newReader(bytes.TrimSpace(raw), "payload")
	var p struct {
		H   string
		Exp int64
		T   *string
	}
	read(r, "h", true, &p.H)
	read(r, "exp", true, &p.Exp)
	readOpt(r, "t", &p.T)
	if r.err() != nil {
		return 0, errBadPaylod
	}
	if !strings.EqualFold(p.H, host) {
		return 0, errWrongHost
	}
	if p.Exp <= now {
		return 0, errExpired
	}
	// A token without a team claim does not pass a route that names a team.
	if team != "" && (p.T == nil || *p.T != team) {
		return 0, errWrongTeam
	}
	return p.Exp, nil
}

// cookieValue is the value of cookie name in a Cookie header.
func cookieValue(header, name string) (string, bool) {
	for c := range strings.SplitSeq(header, ";") {
		if k, v, ok := strings.Cut(strings.TrimSpace(c), "="); ok && k == name {
			return v, true
		}
	}
	return "", false
}

// stripCookie is the Cookie header without our access cookie, for proxied
// requests.
func stripCookie(header string) string {
	var keep []string
	for c := range strings.SplitSeq(header, ";") {
		c = strings.TrimSpace(c)
		if k, _, ok := strings.Cut(c, "="); c == "" || ok && k == accessCookie {
			continue
		}
		keep = append(keep, c)
	}
	return strings.Join(keep, "; ")
}
