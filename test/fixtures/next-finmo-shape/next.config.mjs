// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

/** @type {import('next').NextConfig} */
const nextConfig = {
  output: "standalone",
  // The fixture has no ESLint setup; next build would only warn.
  eslint: { ignoreDuringBuilds: true },
  experimental: {
    // The deck route reads a bundled .pptx with fs at runtime; tracing
    // includes it in .next/standalone (Next.js 14 keeps this option under
    // experimental).
    outputFileTracingIncludes: {
      "/api/analytics/board-deck": ["./lib/assets/deck-template.pptx"],
    },
  },
};

export default nextConfig;
