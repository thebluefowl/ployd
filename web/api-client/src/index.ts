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
  const client = createFetchClient<paths>({ baseUrl: "/api/v1", credentials: "same-origin", ...options });
  // The API's CSRF check wants Content-Type: application/json on every unsafe
  // request; openapi-fetch leaves it off when there is no body (logout, cancel, ...).
  client.use({
    onRequest({ request }) {
      if (!["GET", "HEAD", "OPTIONS"].includes(request.method) && !request.headers.has("Content-Type")) {
        request.headers.set("Content-Type", "application/json");
      }
      return request;
    },
  });
  return client;
}
