// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package installkey reads the install key as hack/export-install-key.sh
// exports it (WP-32): a Secret manifest whose data holds one entry per key
// id (the key in base64, as the envelope's key directory stores it) and
// "current" naming the key new values are sealed with. The restore drill
// and the runbook's check use it to prove a backup's secrets open with the
// exported key, and only with it.
package installkey

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/thebluefowl/ployd/internal/crypto/envelope"
)

// SecretName is the Secret the chart keeps the install key in.
const SecretName = "ployd-install-key" //nolint:gosec // a Secret name, not a credential

type secret struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Data map[string]string `json:"data"`
}

// Parse reads an exported install key manifest into envelope keys.
func Parse(manifest []byte) (*envelope.StaticKeys, error) {
	var s secret
	if err := yaml.Unmarshal(manifest, &s); err != nil {
		return nil, fmt.Errorf("installkey: %w", err)
	}
	if s.Kind != "Secret" || s.Metadata.Name != SecretName {
		return nil, fmt.Errorf("installkey: want Secret %s, got %s %q", SecretName, s.Kind, s.Metadata.Name)
	}
	return FromData(s.Data)
}

// FromData reads a Secret's data map (values base64, as in the API).
func FromData(data map[string]string) (*envelope.StaticKeys, error) {
	keys := map[string][]byte{}
	current := ""
	for id, v := range data {
		file, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			return nil, fmt.Errorf("installkey: entry %q is not base64: %w", id, err)
		}
		content := strings.TrimSpace(string(file))
		if id == "current" {
			current = content
			continue
		}
		k, err := base64.StdEncoding.DecodeString(content)
		if err != nil {
			return nil, fmt.Errorf("installkey: key %q is not base64: %w", id, err)
		}
		keys[id] = k
	}
	if len(keys) == 0 {
		return nil, errors.New("installkey: no keys")
	}
	if current == "" {
		return nil, errors.New(`installkey: no "current" entry`)
	}
	return envelope.NewStaticKeys(current, keys)
}
