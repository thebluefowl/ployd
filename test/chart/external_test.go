// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package chart

import (
	"strings"
	"testing"
)

// WP-28: the allowed External Secrets Operator stores reach the PloydConfig,
// and an external Loki can be reached with a token and a CA.

func TestExternalSecretStores(t *testing.T) {
	if v := get(find(mustRender(t), "PloydConfig", "ployd"), "spec.externalSecrets"); v != nil {
		t.Errorf("stores allowed by default: %v", v)
	}
	pc := find(mustRender(t, "ployd.externalSecrets.allowedStores[0].name=vault"), "PloydConfig", "ployd")
	expect(t, pc, "spec.externalSecrets.allowedStores[0].name", "vault")
}

func collectorConfig(t *testing.T, sets ...string) string {
	t.Helper()
	cm := find(mustRender(t, sets...), "ConfigMap", "ployd-collector")
	cfg, ok := get(cm, "data").(map[string]any)["config.yaml"].(string)
	if !ok {
		t.Fatal("no collector config")
	}
	return cfg
}

func TestExternalObservabilityAuth(t *testing.T) {
	base := []string{"observability.level=external", "observability.lokiURL=https://loki.corp"}
	if cfg := collectorConfig(t, base...); strings.Contains(cfg, "auth:") || strings.Contains(cfg, "ca_file") {
		t.Errorf("collector authenticates without credentials:\n%s", cfg)
	}
	cfg := collectorConfig(t, append(base, "observability.auth.secretName=obs", "observability.auth.type=bearer", "observability.auth.ca=true")...)
	for _, want := range []string{"authenticator: bearertokenauth", "extensions: [bearertokenauth]", "ca_file: /etc/ployd/observability-ca/ca.crt"} {
		if !strings.Contains(cfg, want) {
			t.Errorf("collector config lacks %q:\n%s", want, cfg)
		}
	}
	if _, errOut := render(t, append(base, "observability.auth.secretName=obs", "observability.auth.type=digest")...); !strings.Contains(errOut, "bearer or basic") {
		t.Errorf("helm said %q", errOut)
	}
}
