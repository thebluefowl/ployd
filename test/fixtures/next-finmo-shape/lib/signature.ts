// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

import { createHmac, timingSafeEqual } from "node:crypto";

// Slack-style request signing: v0=hex(hmac_sha256(secret, "v0:<ts>:<body>")).
export function validSignature(secret: string | undefined, ts: string | null, body: string, sig: string | null): boolean {
  if (!secret || !ts || !sig) return false;
  const want = "v0=" + createHmac("sha256", secret).update(`v0:${ts}:${body}`).digest("hex");
  const a = Buffer.from(want);
  const b = Buffer.from(sig);
  return a.length === b.length && timingSafeEqual(a, b);
}

// A shared secret in a header, as webhook senders use.
export function validSecret(secret: string | undefined, got: string | null): boolean {
  if (!secret || !got) return false;
  const a = Buffer.from(secret);
  const b = Buffer.from(got);
  return a.length === b.length && timingSafeEqual(a, b);
}
