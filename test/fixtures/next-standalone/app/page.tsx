// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

import { marker } from "@/lib/marker";

export const dynamic = "force-dynamic";

export default function Home() {
  return (
    <main>
      <h1>Hello from the Ployd next-standalone fixture</h1>
      <p>{marker}</p>
    </main>
  );
}
