// SPDX-License-Identifier: MIT
// Copyright (c) 2026 The Ployd Authors

// The preload ployd-build adds to every Node.js server image:
//   NODE_OPTIONS="--require /app/.ployd/functions/index.cjs"
// It needs no change to the app: waitUntil from @vercel/functions or
// @ployd/functions is tracked, and the pod answers /__ployd/inflight on
// PLOYD_INFLIGHT_PORT (default 9464) for the preStop hook and preview sleep.

"use strict";

require("./core.cjs").install();
