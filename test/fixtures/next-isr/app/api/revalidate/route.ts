// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

import { revalidatePath } from "next/cache";

export const dynamic = "force-dynamic";

export async function GET() {
  revalidatePath("/isr");
  return Response.json({ revalidated: "/isr", at: Date.now() });
}
