// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import type { EnvKind } from "./api.ts";

export function shortSha(sha?: string): string {
  return sha ? sha.slice(0, 7) : "";
}

/** IDs are opaque; this only trims them for display. */
export function shortId(id?: string): string {
  return id ? id.slice(-6) : "";
}

export function ago(iso?: string, now = Date.now()): string {
  if (!iso) return "";
  const s = Math.max(0, Math.round((now - Date.parse(iso)) / 1000));
  if (s < 60) return `${s}s ago`;
  if (s < 3600) return `${Math.floor(s / 60)}m ago`;
  if (s < 86400) return `${Math.floor(s / 3600)}h ago`;
  return `${Math.floor(s / 86400)}d ago`;
}

export function duration(from?: string, to?: string): string {
  if (!from || !to) return "";
  const s = Math.max(0, Math.round((Date.parse(to) - Date.parse(from)) / 1000));
  return s < 60 ? `${s}s` : `${Math.floor(s / 60)}m ${s % 60}s`;
}

export const KIND_LABEL: Record<EnvKind, string> = { build: "Build", runtime: "Runtime", runtime_public: "Public" };

export function scopeLabel(scope: string): string {
  return scope.startsWith("branch:") ? `Branch ${scope.slice(7)}` : scope === "production" ? "Production" : "Preview";
}
