// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { useQuery } from "@tanstack/react-query";
import { useSearchParams } from "react-router";

import { api, call, loginUrl, oidcLoginUrl } from "../api.ts";

export function Login() {
  const [params] = useSearchParams();
  const next = params.get("next");
  const safeNext = next && next.startsWith("/") && !next.startsWith("//") ? next : "/";
  const providers = useQuery({
    queryKey: ["auth-providers"],
    queryFn: () => call<{ github: boolean; oidc?: { displayName: string } }>(api.GET("/auth/providers")),
    retry: false,
  });
  const oidc = providers.data?.oidc;
  return (
    <div className="login">
      <div className="card login-card">
        <h1>Sign in to Ployd</h1>
        {params.get("error") === "not_allowed" && (
          <div className="note note-bad" role="alert">
            This account is not allowed to sign in. Ask a platform admin to add your GitHub organisation or OIDC group, or to invite you.
          </div>
        )}
        {params.get("error") === "oidc" && (
          <div className="note note-bad" role="alert">
            Single sign-on did not complete. Try again, or ask a platform admin to check the OIDC settings.
          </div>
        )}
        <a className="btn btn-primary btn-block" href={loginUrl(safeNext)}>
          Continue with GitHub
        </a>
        {oidc && (
          <a className="btn btn-block" href={oidcLoginUrl(safeNext)}>
            Continue with {oidc.displayName}
          </a>
        )}
        <p className="muted small">You will be asked to authorise the Ployd GitHub App on first sign-in.</p>
      </div>
    </div>
  );
}
