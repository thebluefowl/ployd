// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

import { marker } from "@/lib/marker";

export const dynamic = "force-dynamic";

export default function Login() {
  return (
    <main>
      <h1>Sign in</h1>
      <p>Set the app_session cookie to an @example.com address.</p>
      <p>{marker}</p>
    </main>
  );
}
