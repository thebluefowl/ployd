// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { type ReactNode, useEffect, useRef } from "react";

import { ApiError } from "../api.ts";

const STATUS_TONE: Record<string, string> = {
  succeeded: "ok",
  running: "info",
  queued: "muted",
  awaiting_approval: "warn",
  failed: "bad",
  cancelled: "muted",
  skipped: "muted",
  building: "info",
  sleeping: "muted",
  waking: "info",
  deleted: "muted",
  timed_out: "bad",
  skipped_overlap: "warn",
};

export function StatusPill({ status }: { status: string }) {
  return (
    <span className={`pill pill-${STATUS_TONE[status] ?? "muted"}`} data-status={status}>
      {status.replace(/_/g, " ")}
    </span>
  );
}

/** Marks a setting that ployd.toml owns; it is read-only in the dashboard. */
export function RepoBadge() {
  return (
    <span className="badge badge-repo" title="Change it in ployd.toml and push">
      Defined in ployd.toml
    </span>
  );
}

export function ErrorNote({ error }: { error: unknown }) {
  if (!error) return null;
  const msg = error instanceof ApiError ? error.message : error instanceof Error ? error.message : String(error);
  return (
    <div className="note note-bad" role="alert">
      {msg}
    </div>
  );
}

export function Loading() {
  return <div className="muted pad">Loading…</div>;
}

export function Dialog({ title, children, onClose }: { title: string; children: ReactNode; onClose: () => void }) {
  const ref = useRef<HTMLDivElement>(null);
  const close = useRef(onClose);
  useEffect(() => {
    close.current = onClose;
  });
  useEffect(() => {
    const opener = document.activeElement as HTMLElement | null;
    ref.current?.focus();
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") return close.current();
      if (e.key !== "Tab" || !ref.current) return;
      // Keep Tab inside the dialog.
      const items = [...ref.current.querySelectorAll<HTMLElement>("a[href], button, input, select, textarea, [tabindex]:not([tabindex='-1'])")].filter((el) => !(el as HTMLInputElement).disabled);
      const first = items[0] ?? ref.current;
      const last = items[items.length - 1] ?? ref.current;
      const at = document.activeElement;
      if (!ref.current.contains(at) || (e.shiftKey && (at === first || at === ref.current))) {
        e.preventDefault();
        (e.shiftKey ? last : first).focus();
      } else if (!e.shiftKey && at === last) {
        e.preventDefault();
        first.focus();
      }
    };
    window.addEventListener("keydown", onKey);
    return () => {
      window.removeEventListener("keydown", onKey);
      opener?.focus?.();
    };
  }, []);
  return (
    <div className="backdrop" onMouseDown={(e) => e.target === e.currentTarget && onClose()}>
      <div className="dialog" role="dialog" aria-modal="true" aria-label={title} tabIndex={-1} ref={ref}>
        <h2>{title}</h2>
        {children}
      </div>
    </div>
  );
}
