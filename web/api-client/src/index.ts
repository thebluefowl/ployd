// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import createFetchClient, { type ClientOptions } from "openapi-fetch";

import type { components, paths } from "./schema.ts";

export type { components, paths };
export type Schemas = components["schemas"];

/**
 * A typed client for ployd-api. In the dashboard, pass no options: requests
 * go to /api/v1 on the same origin with the session cookie.
 */
export function createClient(options: ClientOptions = {}) {
  return createFetchClient<paths>({ baseUrl: "/api/v1", credentials: "same-origin", ...options });
}
