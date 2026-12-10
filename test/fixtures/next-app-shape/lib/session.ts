// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// A cookie check stands in for a real sign-in: the fixture only needs the
// shape (middleware plus routes that authenticate themselves).
export const SESSION_COOKIE = "app_session";

type CookieReader = { cookies: { get(name: string): { value: string } | undefined } };

export function sessionOf(req: CookieReader): string | null {
  const v = req.cookies.get(SESSION_COOKIE)?.value;
  return v && /^[a-z0-9._-]+@example\.com$/.test(v) ? v : null;
}

export function unauthorized(): Response {
  return Response.json({ error: { code: "unauthorized", message: "sign in first" } }, { status: 401 });
}
