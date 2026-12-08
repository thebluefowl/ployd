// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package envelope

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// KeySource provides install keys (KEKs). The current key wraps new data
// keys; older keys stay available to unwrap values sealed before a rotation.
type KeySource interface {
	// Current returns the id and bytes of the key new values are wrapped with.
	Current(ctx context.Context) (id string, key []byte, err error)
	// Get returns the key with the given id, or ErrUnknownKey.
	Get(ctx context.Context, id string) ([]byte, error)
}

var keyIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// StaticKeys is a KeySource over keys held in memory.
type StaticKeys struct {
	current string
	keys    map[string][]byte
}

// NewStaticKeys returns a KeySource with the given keys; current names the
// one used for new values. Every key must be 32 bytes.
func NewStaticKeys(current string, keys map[string][]byte) (*StaticKeys, error) {
	s := &StaticKeys{current: current, keys: make(map[string][]byte, len(keys))}
	for id, k := range keys {
		if !keyIDPattern.MatchString(id) {
			return nil, fmt.Errorf("envelope: invalid key id %q", id)
		}
		if len(k) != KeySize {
			return nil, fmt.Errorf("envelope: key %q must be %d bytes, got %d", id, KeySize, len(k))
		}
		s.keys[id] = append([]byte(nil), k...)
	}
	if _, ok := s.keys[current]; !ok {
		return nil, fmt.Errorf("envelope: current key %q not among the keys", current)
	}
	return s, nil
}

// Current implements KeySource.
func (s *StaticKeys) Current(context.Context) (string, []byte, error) {
	return s.current, s.keys[s.current], nil
}

// Get implements KeySource.
func (s *StaticKeys) Get(_ context.Context, id string) ([]byte, error) {
	k, ok := s.keys[id]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownKey, id)
	}
	return k, nil
}

// KeysFromDir reads install keys from a directory, the layout of a mounted
// Kubernetes Secret: one file per key named after its id, holding the key in
// standard base64 (32 bytes decoded). A file named "current" holds the id of
// the key to wrap with; without it the lexically greatest id is current
// (ids like "k2026-12" sort by date). Kubernetes' "..data" links and other
// dot files are ignored.
func KeysFromDir(dir string) (*StaticKeys, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("envelope: read key dir: %w", err)
	}
	keys := map[string][]byte{}
	current := ""
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || e.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // operator-supplied mount path
		if err != nil {
			return nil, fmt.Errorf("envelope: read key %q: %w", name, err)
		}
		if name == "current" {
			current = strings.TrimSpace(string(b))
			continue
		}
		k, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
		if err != nil {
			return nil, fmt.Errorf("envelope: key %q is not base64: %w", name, err)
		}
		keys[name] = k
	}
	return withDefaultCurrent(current, keys)
}

// KeysFromEnv reads install keys from an environment variable holding
// "id:base64[,id:base64...]". The first key is current.
func KeysFromEnv(name string) (*StaticKeys, error) {
	v := os.Getenv(name)
	if v == "" {
		return nil, fmt.Errorf("envelope: %s is not set", name)
	}
	return ParseKeys(v)
}

// ParseKeys parses "id:base64[,id:base64...]"; the first key is current.
func ParseKeys(v string) (*StaticKeys, error) {
	keys := map[string][]byte{}
	current := ""
	for _, part := range strings.Split(v, ",") {
		id, b64, ok := strings.Cut(strings.TrimSpace(part), ":")
		if !ok {
			return nil, errors.New("envelope: key list must be id:base64 pairs")
		}
		k, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, fmt.Errorf("envelope: key %q is not base64: %w", id, err)
		}
		if current == "" {
			current = id
		}
		keys[id] = k
	}
	return NewStaticKeys(current, keys)
}

func withDefaultCurrent(current string, keys map[string][]byte) (*StaticKeys, error) {
	if len(keys) == 0 {
		return nil, errors.New("envelope: no keys found")
	}
	if current == "" {
		ids := make([]string, 0, len(keys))
		for id := range keys {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		current = ids[len(ids)-1]
	}
	return NewStaticKeys(current, keys)
}

// LocalWrapper wraps data keys with AES-256-GCM under a KEK from a KeySource.
type LocalWrapper struct {
	Keys KeySource
}

// NewLocal returns an Envelope whose data keys are wrapped by keys.
func NewLocal(keys KeySource) *Envelope { return New(&LocalWrapper{Keys: keys}) }

// Wrap implements Wrapper.
func (l *LocalWrapper) Wrap(ctx context.Context, dek []byte) (string, []byte, error) {
	id, kek, err := l.Keys.Current(ctx)
	if err != nil {
		return "", nil, err
	}
	nonce, ct, err := gcmSeal(kek, dek, []byte("ployd-dek:"+id))
	if err != nil {
		return "", nil, err
	}
	return id, append(nonce, ct...), nil
}

// Unwrap implements Wrapper.
func (l *LocalWrapper) Unwrap(ctx context.Context, id string, wrapped []byte) ([]byte, error) {
	kek, err := l.Keys.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(wrapped) < nonceSize {
		return nil, ErrMalformed
	}
	return gcmOpen(kek, wrapped[:nonceSize], wrapped[nonceSize:], []byte("ployd-dek:"+id))
}

// CurrentKeyID implements Wrapper.
func (l *LocalWrapper) CurrentKeyID(ctx context.Context) (string, error) {
	id, _, err := l.Keys.Current(ctx)
	return id, err
}

// ErrKMSNotImplemented is returned by KMSWrapper until a KMS backend exists.
var ErrKMSNotImplemented = errors.New("envelope: KMS backend not implemented")

// KMS is the interface a cloud KMS backend (AWS KMS, GCP KMS, Vault transit)
// implements: it encrypts and decrypts small payloads under a named key that
// never leaves the KMS.
type KMS interface {
	Encrypt(ctx context.Context, keyID string, plaintext []byte) ([]byte, error)
	Decrypt(ctx context.Context, keyID string, ciphertext []byte) ([]byte, error)
}

// KMSWrapper wraps data keys with a KMS. Stub: no KMS backend ships yet, so
// with a nil KMS every call returns ErrKMSNotImplemented.
type KMSWrapper struct {
	KMS   KMS
	KeyID string
}

// Wrap implements Wrapper.
func (k *KMSWrapper) Wrap(ctx context.Context, dek []byte) (string, []byte, error) {
	if k.KMS == nil {
		return "", nil, ErrKMSNotImplemented
	}
	ct, err := k.KMS.Encrypt(ctx, k.KeyID, dek)
	return "kms:" + k.KeyID, ct, err
}

// Unwrap implements Wrapper.
func (k *KMSWrapper) Unwrap(ctx context.Context, id string, wrapped []byte) ([]byte, error) {
	if k.KMS == nil {
		return nil, ErrKMSNotImplemented
	}
	keyID, ok := strings.CutPrefix(id, "kms:")
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownKey, id)
	}
	return k.KMS.Decrypt(ctx, keyID, wrapped)
}

// CurrentKeyID implements Wrapper.
func (k *KMSWrapper) CurrentKeyID(context.Context) (string, error) {
	if k.KMS == nil {
		return "", ErrKMSNotImplemented
	}
	return "kms:" + k.KeyID, nil
}
