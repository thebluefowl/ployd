// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

import Link from "next/link";
import { marker } from "@/lib/marker";
import { SECTIONS } from "@/lib/sections";

export const dynamic = "force-dynamic";

export default function Home() {
  return (
    <main>
      <h1>Pipeline overview</h1>
      <p>{marker}</p>
      <ul>
        {SECTIONS.map((s) => (
          <li key={s}>
            <Link href={`/sections/${s}`}>{s}</Link>
          </li>
        ))}
      </ul>
    </main>
  );
}
