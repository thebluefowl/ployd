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
