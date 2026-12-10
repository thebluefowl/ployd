// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

export const dynamic = "force-dynamic";
export const maxDuration = 45;

export async function GET() {
  return Response.json({ ok: true });
}
