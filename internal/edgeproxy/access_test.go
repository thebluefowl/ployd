// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"

	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/thebluefowl/ployd/internal/edge/v1"
)

// testKey is a signing key and the AccessKey ployd-api would publish for it.
func testKey(seed byte, kid string) (ed25519.PrivateKey, *pb.AccessKey) {
	sk := ed25519.NewKeyFromSeed(bytesOf(seed, ed25519.SeedSize))
	return sk, &pb.AccessKey{KeyId: kid, PublicKey: sk.Public().(ed25519.PublicKey)}
}

func bytesOf(b byte, n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = b
	}
	return out
}

// signToken signs a token the way ployd-api must.
func signToken(sk ed25519.PrivateKey, kid, host, team string, exp int64) string {
	p := map[string]any{"h": host, "exp": exp}
	if team != "" {
		p["t"] = team
	}
	b, _ := json.Marshal(p)
	head := "v1." + kid + "." + base64.RawURLEncoding.EncodeToString(b)
	return head + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(sk, []byte(head)))
}

func TestTokens(t *testing.T) {
	sk, ak := testKey(1, "k1")
	other, _ := testKey(2, "k1")
	keys := []*pb.AccessKey{ak}
	const now = 1000
	good := signToken(sk, "k1", "p.example", "team_a", 2000)
	check := func(what, token string, keys []*pb.AccessKey, host, team string, at int64, wantExp int64, wantErr error) {
		t.Helper()
		exp, err := verifyToken(token, keys, host, team, at)
		if !errors.Is(err, wantErr) || exp != wantExp {
			t.Errorf("%s: %d, %v; want %d, %v", what, exp, err, wantExp, wantErr)
		}
	}
	check("good", good, keys, "p.example", "team_a", now, 2000, nil)
	check("no team on the route", good, keys, "p.example", "", now, 2000, nil)
	check("host is case-insensitive", good, keys, "P.Example", "team_a", now, 2000, nil)
	check("no team claim", signToken(sk, "k1", "p.example", "", 2000), keys, "p.example", "team_a", now, 0, errWrongTeam)
	check("wrong host", good, keys, "q.example", "team_a", now, 0, errWrongHost)
	check("wrong team", good, keys, "p.example", "team_b", now, 0, errWrongTeam)
	check("expired", good, keys, "p.example", "team_a", 3000, 0, errExpired)
	check("forged", signToken(other, "k1", "p.example", "", 2000), keys, "p.example", "", now, 0, errBadSig)
	check("unknown key", good, nil, "p.example", "", now, 0, errUnknownKy)
	expired := &pb.AccessKey{KeyId: "k1", PublicKey: ak.PublicKey, NotAfter: &timestamppb.Timestamp{Seconds: 500}}
	check("key expired", good, []*pb.AccessKey{expired}, "p.example", "", now, 0, errKeyExpire)
	check("malformed", "v1.k1.x", keys, "p.example", "", now, 0, errMalformed)
	check("short key", good, []*pb.AccessKey{{KeyId: "k1", PublicKey: []byte{1}}}, "p.example", "", now, 0, errBadKey)
}

func TestCookies(t *testing.T) {
	h := "a=1; __ployd_access=tok; b=2"
	if v, ok := cookieValue(h, accessCookie); !ok || v != "tok" {
		t.Errorf("cookieValue = %q %v", v, ok)
	}
	mustEq(t, "stripCookie", stripCookie(h), "a=1; b=2")
	mustEq(t, "stripCookie only ours", stripCookie("__ployd_access=tok"), "")
	mustEq(t, "stripCookie keeps nameless", stripCookie("flag; __ployd_access=x"), "flag")
}
