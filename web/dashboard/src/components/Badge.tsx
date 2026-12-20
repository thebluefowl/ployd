// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import type { ReactNode } from "react";

export type Tone = "neutral" | "ok" | "info" | "warn" | "bad";

/** A small label tinted from its tone, 4px corners. */
export function Badge({ tone = "neutral", title, children }: { tone?: Tone; title?: string; children: ReactNode }) {
  return (
    <span className={`badge${tone === "neutral" ? "" : ` badge-${tone}`}`} title={title}>
      {children}
    </span>
  );
}
