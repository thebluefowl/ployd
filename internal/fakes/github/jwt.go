// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package github

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// GitHub Apps authenticate as the app with an RS256 JWT signed by the app's
// private key (iss = app ID, at most 10 minutes long). The fake checks the
// signature, issuer and expiry the same way, so code under test that signs
// its own JWT is exercised for real.

var b64 = base64.RawURLEncoding

type jwtClaims struct {
	Iss string `json:"iss"`
	Iat int64  `json:"iat"`
	Exp int64  `json:"exp"`
}

// SignAppJWT signs a GitHub App JWT for appID with key, valid from now-60s
// to now+9m, as GitHub recommends.
func SignAppJWT(key *rsa.PrivateKey, appID int64, now time.Time) (string, error) {
	header := b64.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, err := json.Marshal(jwtClaims{
		Iss: strconv.FormatInt(appID, 10),
		Iat: now.Add(-60 * time.Second).Unix(),
		Exp: now.Add(9 * time.Minute).Unix(),
	})
	if err != nil {
		return "", err
	}
	signing := header + "." + b64.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + b64.EncodeToString(sig), nil
}

func verifyAppJWT(token string, pub *rsa.PublicKey, appID int64, now time.Time) error {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return errors.New("malformed JWT")
	}
	var header struct {
		Alg string `json:"alg"`
	}
	hb, err := b64.DecodeString(parts[0])
	if err != nil || json.Unmarshal(hb, &header) != nil || header.Alg != "RS256" {
		return errors.New("JWT header must be RS256")
	}
	sig, err := b64.DecodeString(parts[2])
	if err != nil {
		return errors.New("malformed JWT signature")
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig); err != nil {
		return errors.New("JWT signature does not match the app's key")
	}
	cb, err := b64.DecodeString(parts[1])
	if err != nil {
		return errors.New("malformed JWT claims")
	}
	var c jwtClaims
	if err := json.Unmarshal(cb, &c); err != nil {
		return errors.New("malformed JWT claims")
	}
	if c.Iss != strconv.FormatInt(appID, 10) {
		return fmt.Errorf("JWT issuer %q is not app %d", c.Iss, appID)
	}
	if now.Unix() >= c.Exp {
		return errors.New("JWT has expired")
	}
	if c.Exp-c.Iat > int64((10*time.Minute+time.Minute)/time.Second) {
		return errors.New("JWT lifetime exceeds 10 minutes")
	}
	return nil
}

func encodePrivateKeyPEM(key *rsa.PrivateKey) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
}
