// SPDX-License-Identifier: MIT
// Copyright (c) 2026 The Ployd Authors
import assert from "node:assert/strict";
import { test } from "node:test";

import { packageName } from "./index.ts";

test("exports its name", () => {
  assert.equal(packageName, "@ployd/functions");
});
