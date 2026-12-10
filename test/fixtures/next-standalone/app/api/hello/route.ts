// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

import { marker } from "@/lib/marker";

export const dynamic = "force-dynamic";

export async function GET() {
  return Response.json({ ok: true, marker });
}
