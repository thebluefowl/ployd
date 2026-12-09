// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

import { NextResponse, type NextRequest } from "next/server";
import { SESSION_COOKIE } from "@/lib/session";

// Pages and most /api/* need a session cookie. Routes outside the matcher
// (/api/cron, /api/webhooks, /api/slack, /api/ingest, /api/agent,
// /api/deals, /api/workshop, /api/oauth, /api/health) check for themselves.
export function middleware(req: NextRequest) {
  const session = req.cookies.get(SESSION_COOKIE)?.value;
  if (session) return NextResponse.next();
  if (req.nextUrl.pathname.startsWith("/api/")) {
    return NextResponse.json({ error: { code: "unauthorized", message: "sign in first" } }, { status: 401 });
  }
  const login = new URL("/login", req.url);
  login.searchParams.set("next", req.nextUrl.pathname);
  return NextResponse.redirect(login);
}

export const config = {
  matcher: [
    "/",
    "/sections/:path*",
    "/api/dashboard/:path*",
    "/api/analytics/:path*",
    "/api/admin/:path*",
    "/api/signups/:path*",
    "/api/outbound/:path*",
    "/api/blockers/:path*",
    "/api/copilot/:path*",
    "/api/round-robin/:path*",
  ],
};
