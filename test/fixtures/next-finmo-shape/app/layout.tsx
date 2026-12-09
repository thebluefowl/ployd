// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

import type { Metadata } from "next";

export const metadata: Metadata = { title: "next-finmo-shape", description: "Ployd benchmark fixture" };

export default function RootLayout({ children }: { children: React.ReactNode }) {
  return (
    <html lang="en">
      <body>{children}</body>
    </html>
  );
}
