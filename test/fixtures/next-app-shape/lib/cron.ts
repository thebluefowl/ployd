// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

import { env } from "@/lib/env";

// Vercel (and Ployd's HTTP jobs) call a cron path with
// "Authorization: Bearer $CRON_SECRET". Without a secret every call is
// refused (fails closed).
export function checkCron(req: Request): Response | null {
  const secret = env.CRON_SECRET;
  if (!secret) {
    return Response.json({ error: { code: "not_configured", message: "CRON_SECRET is not set" } }, { status: 503 });
  }
  if (req.headers.get("authorization") !== `Bearer ${secret}`) {
    return Response.json({ error: { code: "unauthorized", message: "bad cron secret" } }, { status: 401 });
  }
  return null;
}

const MAX_HOLD_MS = 50_000;

// holdFor keeps a cron call open for ?holdMs= milliseconds (at most 50 s,
// under the 60 s route timeout), so a test can make a run that is still
// going when the next one is due: the Phase 1 gate checks that Ployd's
// scheduler skips a run rather than overlap it.
export async function holdFor(req: Request): Promise<void> {
  const v = Number(new URL(req.url).searchParams.get("holdMs") ?? 0);
  if (Number.isFinite(v) && v > 0) {
    await new Promise((r) => setTimeout(r, Math.min(v, MAX_HOLD_MS)));
  }
}
