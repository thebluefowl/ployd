// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import type { Schemas } from "../../api.ts";

export type TeamQuota = Schemas["TeamQuota"];
export type Retention = Schemas["Retention"];

/** The quota fields, in the order the forms show them. */
export const QUOTA_FIELDS: { key: keyof TeamQuota; label: string; hint: string; numeric?: boolean }[] = [
  { key: "cpu", label: "CPU (total requests)", hint: "e.g. 8 or 500m" },
  { key: "memory", label: "Memory (total)", hint: "e.g. 16Gi" },
  { key: "storage", label: "Storage", hint: "e.g. 50Gi" },
  { key: "pods", label: "Pods", hint: "most pods at once", numeric: true },
  { key: "maxReplicas", label: "Max replicas per environment", hint: "pod ceiling of one app", numeric: true },
  { key: "buildMinutes", label: "Build minutes per month", hint: "team override only; builds queue at the limit", numeric: true },
  { key: "concurrentBuilds", label: "Concurrent builds", hint: "team override only; the rest queue", numeric: true },
  { key: "defaultCpuRequest", label: "Default CPU request", hint: "per container, e.g. 100m" },
  { key: "defaultMemoryRequest", label: "Default memory request", hint: "per container, e.g. 256Mi" },
  { key: "defaultMemoryLimit", label: "Default memory limit", hint: "per container, e.g. 512Mi" },
];

export const RETENTION_FIELDS: { key: keyof Retention; label: string }[] = [
  { key: "logsDays", label: "Logs" },
  { key: "metricsDays", label: "Metrics" },
  { key: "buildHistoryDays", label: "Build history" },
  { key: "jobRunsDays", label: "Job runs" },
];

const QUANTITY = /^[0-9]+(\.[0-9]+)?(m|k|M|G|T|P|E|Ki|Mi|Gi|Ti|Pi|Ei)?$/;

/** Form values (strings) to a TeamQuota; empty fields are left out. */
export function quotaFromForm(v: Record<string, string>): { quota: TeamQuota; errors: string[] } {
  const quota: Record<string, string | number> = {};
  const errors: string[] = [];
  for (const f of QUOTA_FIELDS) {
    const raw = (v[f.key] ?? "").trim();
    if (!raw) continue;
    if (f.numeric) {
      const n = Number(raw);
      if (!Number.isInteger(n) || n < 1) errors.push(`${f.label} must be a whole number above zero`);
      else quota[f.key] = n;
    } else if (!QUANTITY.test(raw)) {
      errors.push(`${f.label}: "${raw}" is not a Kubernetes quantity`);
    } else {
      quota[f.key] = raw;
    }
  }
  return { quota: quota as TeamQuota, errors };
}

export function quotaToForm(q: TeamQuota | undefined): Record<string, string> {
  return Object.fromEntries(QUOTA_FIELDS.map((f) => [f.key, q?.[f.key] === undefined ? "" : String(q[f.key])]));
}

/** "a, b,, c" -> ["a", "b", "c"] */
export function splitList(s: string): string[] {
  return s
    .split(/[\s,]+/)
    .map((x) => x.trim())
    .filter(Boolean);
}
