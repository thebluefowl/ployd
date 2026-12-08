// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { useSearchParams } from "react-router";

import { loginUrl } from "../api.ts";

export function Login() {
  const [params] = useSearchParams();
  const next = params.get("next");
  const safeNext = next && next.startsWith("/") && !next.startsWith("//") ? next : "/";
  return (
    <div className="login">
      <div className="card login-card">
        <h1>Sign in to Ployd</h1>
        {params.get("error") === "not_allowed" && (
          <div className="note note-bad" role="alert">
            This account is not allowed to sign in. Ask a platform admin to add your GitHub organisation or invite you.
          </div>
        )}
        <a className="btn btn-primary btn-block" href={loginUrl(safeNext)}>
          Continue with GitHub
        </a>
        <p className="muted small">You will be asked to authorise the Ployd GitHub App on first sign-in.</p>
      </div>
    </div>
  );
}
