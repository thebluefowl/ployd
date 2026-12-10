// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// ployd.toml's [deploy] pre (scripts/pre-deploy.mjs) writes a fresh marker
// to a sink before the release takes traffic; the app reads the sink once,
// on its first request (the readiness check), and reports what it found on
// /api/health. A pre command that ran too late would leave the old marker.
// Only the Phase 1 gate e2e runs the sink; elsewhere this is null.
const SINK = "http://ployd-e2e-sink:8080/marker";

let first: Promise<string | null> | undefined;

export function preDeployMarker(): Promise<string | null> {
  first ??= fetch(SINK, { cache: "no-store", signal: AbortSignal.timeout(3000) })
    .then(async (res) => (res.ok ? (((await res.json()) as { value?: string }).value ?? null) : null))
    .catch(() => null);
  return first;
}
