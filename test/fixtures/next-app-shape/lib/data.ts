// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Invented numbers, the same for the same key: enough for a route to
// answer with a JSON body of a realistic size. Kept in memory for a minute
// as a server app keeps aggregates in an external cache.
const cache = new Map<string, { at: number; value: Summary }>();

export type Summary = { key: string; generatedAt: string; rows: { id: string; value: number }[] };

function seeded(key: string): () => number {
  let h = 2166136261;
  for (let i = 0; i < key.length; i++) h = Math.imul(h ^ key.charCodeAt(i), 16777619);
  return () => {
    h = Math.imul(h ^ (h >>> 15), 2246822507);
    h = Math.imul(h ^ (h >>> 13), 3266489909);
    return ((h ^= h >>> 16) >>> 0) / 4294967296;
  };
}

export function summarize(key: string, params?: URLSearchParams): Summary {
  const k = params && params.size > 0 ? `${key}?${params.toString()}` : key;
  const hit = cache.get(k);
  if (hit && Date.now() - hit.at < 60_000) return hit.value;
  const rnd = seeded(k);
  const rows = Array.from({ length: 20 }, (_, i) => ({ id: `${key}-${i}`, value: Math.round(rnd() * 100_000) }));
  const value = { key: k, generatedAt: new Date().toISOString(), rows };
  cache.set(k, { at: Date.now(), value });
  return value;
}
