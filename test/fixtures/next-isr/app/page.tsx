// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

import Link from "next/link";

export default function Home() {
  return (
    <main>
      <p>Hello from the Ployd next-isr fixture</p>
      <Link href="/isr">ISR page</Link>
    </main>
  );
}
