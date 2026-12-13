// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { createClient, type Schemas } from "@ployd/api-client";

export type { Schemas };
export type Project = Schemas["Project"];
export type Build = Schemas["Build"];
export type Release = Schemas["Release"];
export type Environment = Schemas["Environment"];
export type EnvVar = Schemas["EnvVar"];
export type EnvKind = Schemas["EnvKind"];
export type LogLine = Schemas["LogLine"];
export type Me = Schemas["Me"];
export type Job = Schemas["Job"];
export type JobRun = Schemas["JobRun"];

/** Same-origin client for /api/v1 with the session cookie. */
export const api = createClient();

/** Base path of the API, for things openapi-fetch does not do (SSE). */
export const API_BASE = "/api/v1";

export class ApiError extends Error {
  readonly status: number;
  readonly code: string;
  constructor(status: number, code: string, message: string) {
    super(message);
    this.status = status;
    this.code = code;
  }
}

interface FetchResult<T> {
  data?: T;
  error?: unknown;
  response: Response;
}

/** Unwraps an openapi-fetch result, throwing ApiError on an error response. */
export async function call<T>(p: Promise<FetchResult<T>>): Promise<T> {
  const { data, error, response } = await p;
  if (!response.ok) {
    const e = (error as { error?: { code?: string; message?: string } } | undefined)?.error;
    throw new ApiError(response.status, e?.code ?? "internal", e?.message ?? `${response.status} ${response.statusText}`);
  }
  return data as T;
}

export function loginUrl(next: string): string {
  return `${API_BASE}/auth/github/login?redirect_to=${encodeURIComponent(next)}`;
}

export function oidcLoginUrl(next: string): string {
  return `${API_BASE}/auth/oidc/login?redirect_to=${encodeURIComponent(next)}`;
}

export type Role = Schemas["Role"];
export type Member = Schemas["Member"];
export type ApiToken = Schemas["ApiToken"];
export type Team = Schemas["Team"];
export type PloydEvent = Schemas["Event"];

export function buildLogsUrl(buildId: string): string {
  return `${API_BASE}/builds/${encodeURIComponent(buildId)}/logs`;
}
