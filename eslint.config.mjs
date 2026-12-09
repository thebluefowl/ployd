// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import js from "@eslint/js";
import tseslint from "typescript-eslint";

export default tseslint.config(
  { ignores: ["**/dist/**", "**/node_modules/**", "target/**", "charts/**", "**/playwright-report/**", "**/test-results/**", "**/testdata/**", "test/fixtures/**"] },
  js.configs.recommended,
  ...tseslint.configs.recommended,
);
