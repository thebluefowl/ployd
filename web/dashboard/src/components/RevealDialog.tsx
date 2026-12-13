// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// Break-glass reveal of a secret value (WP-18e): a reason is required,
// the read is audited and the team's role managers are notified.
import { useMutation } from "@tanstack/react-query";
import { useState } from "react";

import { api, call, type EnvVar } from "../api.ts";
import { Dialog, ErrorNote } from "./ui.tsx";

export const MIN_REASON = 10;

export function RevealDialog({ v, onClose }: { v: EnvVar; onClose: () => void }) {
  const [reason, setReason] = useState("");
  const reveal = useMutation({
    mutationFn: () => call<EnvVar>(api.POST("/env-vars/{envVar}/reveal", { params: { path: { envVar: v.id } }, body: { reason: reason.trim() } })),
  });
  const ok = reason.trim().length >= MIN_REASON;
  return (
    <Dialog title={`Reveal ${v.key}`} onClose={onClose}>
      {reveal.data ? (
        <div className="stack">
          <label>
            Value
            <input className="mono" readOnly value={reveal.data.value ?? ""} aria-label="Revealed value" onFocus={(e) => e.currentTarget.select()} />
          </label>
          <div className="row gap end">
            <button className="btn" onClick={onClose}>
              Close
            </button>
          </div>
        </div>
      ) : (
        <form
          className="form"
          onSubmit={(e) => {
            e.preventDefault();
            if (ok) reveal.mutate();
          }}
        >
          <div className="note note-warn">
            This is a break-glass action. Your name and reason are written to the audit log, and the team&apos;s owners are notified.
          </div>
          <label>
            Reason
            <textarea value={reason} onChange={(e) => setReason(e.target.value)} minLength={MIN_REASON} maxLength={1000} required placeholder="Incident 42: checking the database host" />
          </label>
          <ErrorNote error={reveal.error} />
          <div className="row gap end">
            <button type="button" className="btn" onClick={onClose}>
              Cancel
            </button>
            <button className="btn btn-danger" type="submit" disabled={!ok || reveal.isPending}>
              Reveal value
            </button>
          </div>
        </form>
      )}
    </Dialog>
  );
}
