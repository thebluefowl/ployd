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
    // experimental). ployd.toml's [deploy] pre runs scripts/pre-deploy.mjs
    // on the release image, so it rides along with the health route.
    outputFileTracingIncludes: {
      "/api/analytics/board-deck": ["./lib/assets/deck-template.pptx"],
      "/api/health": ["./scripts/pre-deploy.mjs"],
    },
  },
};

export default nextConfig;
