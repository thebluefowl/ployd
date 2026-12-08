// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package envelope encrypts secret column values (env var values, database
// URLs, OIDC client secrets) with envelope encryption: every value gets a
// fresh random 256-bit data key (DEK), the value is sealed with AES-256-GCM
// under that DEK, and the DEK is wrapped by a key-encryption key (KEK). The
// KEK is the install key, read from a Kubernetes Secret (KeySource), or in
// future a KMS (KMS, stubbed). The KEK's id is stored inside every sealed
// value so keys can be rotated: Rewrap re-wraps only the DEK under the
// current KEK, leaving the ciphertext untouched.
//
// Sealed layout (all lengths big-endian uint16):
//
//	version(1)=1 | len(kekID) | kekID | len(wrappedDEK) | wrappedDEK | nonce(12) | ciphertext+tag
//
// A caller passes associated data (AAD) that names where the value lives,
// e.g. "env_var:var_01...". A value copied to another row then fails to
// open instead of decrypting under the wrong name.
package envelope

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	formatV1 = 1
	// KeySize is the size of a KEK and of a DEK: AES-256.
	KeySize   = 32
	nonceSize = 12
)

var (
	// ErrMalformed is returned for a sealed value that cannot be parsed.
	ErrMalformed = errors.New("envelope: malformed sealed value")
	// ErrUnknownKey is returned when the KEK a value names is not available.
	ErrUnknownKey = errors.New("envelope: unknown key id")
	// ErrDecrypt is returned when authentication fails (wrong key, wrong AAD
	// or tampered bytes).
	ErrDecrypt = errors.New("envelope: decryption failed")
)

// Wrapper wraps and unwraps data keys. LocalWrapper does it with a KEK from a
// KeySource; a KMS-backed Wrapper calls the KMS instead.
type Wrapper interface {
	// Wrap encrypts dek under the current KEK and returns that KEK's id.
	Wrap(ctx context.Context, dek []byte) (kekID string, wrapped []byte, err error)
	// Unwrap decrypts a DEK wrapped by the KEK named kekID.
	Unwrap(ctx context.Context, kekID string, wrapped []byte) ([]byte, error)
	// CurrentKeyID is the id Wrap would use now.
	CurrentKeyID(ctx context.Context) (string, error)
}

// Envelope seals and opens values.
type Envelope struct {
	w Wrapper
}

// New returns an Envelope over w.
func New(w Wrapper) *Envelope { return &Envelope{w: w} }

// Seal encrypts plaintext with a fresh DEK bound to aad.
func (e *Envelope) Seal(ctx context.Context, plaintext, aad []byte) ([]byte, error) {
	dek := make([]byte, KeySize)
	if _, err := rand.Read(dek); err != nil {
		return nil, fmt.Errorf("envelope: data key: %w", err)
	}
	defer clear(dek)
	kekID, wrapped, err := e.w.Wrap(ctx, dek)
	if err != nil {
		return nil, fmt.Errorf("envelope: wrap data key: %w", err)
	}
	nonce, ct, err := gcmSeal(dek, plaintext, aad)
	if err != nil {
		return nil, err
	}
	return encode(kekID, wrapped, nonce, ct)
}

// Open decrypts a value sealed by Seal with the same aad.
func (e *Envelope) Open(ctx context.Context, sealed, aad []byte) ([]byte, error) {
	p, err := decode(sealed)
	if err != nil {
		return nil, err
	}
	dek, err := e.w.Unwrap(ctx, p.kekID, p.wrapped)
	if err != nil {
		return nil, err
	}
	defer clear(dek)
	return gcmOpen(dek, p.nonce, p.ct, aad)
}

// Rewrap re-wraps the value's data key under the current KEK. The value's
// ciphertext is unchanged. It is a no-op copy when the value already uses
// the current KEK.
func (e *Envelope) Rewrap(ctx context.Context, sealed []byte) ([]byte, error) {
	p, err := decode(sealed)
	if err != nil {
		return nil, err
	}
	cur, err := e.w.CurrentKeyID(ctx)
	if err != nil {
		return nil, err
	}
	if cur == p.kekID {
		return append([]byte(nil), sealed...), nil
	}
	dek, err := e.w.Unwrap(ctx, p.kekID, p.wrapped)
	if err != nil {
		return nil, err
	}
	defer clear(dek)
	kekID, wrapped, err := e.w.Wrap(ctx, dek)
	if err != nil {
		return nil, err
	}
	return encode(kekID, wrapped, p.nonce, p.ct)
}

// KeyID returns the id of the KEK a sealed value was wrapped with, so a
// rotation job can find values still on an old key.
func KeyID(sealed []byte) (string, error) {
	p, err := decode(sealed)
	if err != nil {
		return "", err
	}
	return p.kekID, nil
}

type parts struct {
	kekID   string
	wrapped []byte
	nonce   []byte
	ct      []byte
}

func encode(kekID string, wrapped, nonce, ct []byte) ([]byte, error) {
	if len(kekID) == 0 || len(kekID) > 0xffff || len(wrapped) > 0xffff {
		return nil, ErrMalformed
	}
	out := make([]byte, 0, 1+2+len(kekID)+2+len(wrapped)+len(nonce)+len(ct))
	out = append(out, formatV1)
	out = binary.BigEndian.AppendUint16(out, uint16(len(kekID))) //nolint:gosec // bounded above
	out = append(out, kekID...)
	out = binary.BigEndian.AppendUint16(out, uint16(len(wrapped))) //nolint:gosec // bounded above
	out = append(out, wrapped...)
	out = append(out, nonce...)
	out = append(out, ct...)
	return out, nil
}

func decode(b []byte) (parts, error) {
	var p parts
	if len(b) < 1 || b[0] != formatV1 {
		return p, ErrMalformed
	}
	b = b[1:]
	read := func() ([]byte, bool) {
		if len(b) < 2 {
			return nil, false
		}
		n := int(binary.BigEndian.Uint16(b))
		b = b[2:]
		if len(b) < n {
			return nil, false
		}
		v := b[:n]
		b = b[n:]
		return v, true
	}
	id, ok := read()
	if !ok || len(id) == 0 {
		return p, ErrMalformed
	}
	w, ok := read()
	if !ok {
		return p, ErrMalformed
	}
	if len(b) < nonceSize+16 {
		return p, ErrMalformed
	}
	p.kekID = string(id)
	p.wrapped = w
	p.nonce = b[:nonceSize]
	p.ct = b[nonceSize:]
	return p, nil
}

func gcmSeal(key, plaintext, aad []byte) (nonce, ct []byte, err error) {
	g, err := newGCM(key)
	if err != nil {
		return nil, nil, err
	}
	nonce = make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, nil, fmt.Errorf("envelope: nonce: %w", err)
	}
	return nonce, g.Seal(nil, nonce, plaintext, aad), nil
}

func gcmOpen(key, nonce, ct, aad []byte) ([]byte, error) {
	g, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	pt, err := g.Open(nil, nonce, ct, aad)
	if err != nil {
		return nil, ErrDecrypt
	}
	return pt, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("envelope: key must be %d bytes, got %d", KeySize, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}
