// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// An ISR page: rendered once, kept for an hour, rendered again after
// revalidatePath("/isr") (GET /api/revalidate). Until @ployd/next-cache
// the cache is each replica's own (the e2e test runs one replica).
export const revalidate = 3600;

export default function ISR() {
  const stamp = `${Date.now()}-${Math.random().toString(36).slice(2, 10)}`;
  return (
    <main>
      <p>
        generated <span id="stamp">{stamp}</span>
      </p>
    </main>
  );
}
