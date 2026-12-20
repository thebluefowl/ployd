// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { type ReactNode, useEffect, useRef } from "react";

import { ApiError } from "../api.ts";
import { IconFile } from "./icons.tsx";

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

// The pill's mark, as the design draws it: a dot when it is up, a ring
// while it waits or runs, a diamond when it failed, a cross when stopped.
const MARK: Record<string, string> = {
  ok: "M6 1a5 5 0 1 0 0 10A5 5 0 0 0 6 1z",
  info: "M6 1.8a4.2 4.2 0 1 0 0 8.4 4.2 4.2 0 0 0 0-8.4z",
  muted: "M6 1.8a4.2 4.2 0 1 0 0 8.4 4.2 4.2 0 0 0 0-8.4z",
  warn: "M6 1.8a4.2 4.2 0 1 0 0 8.4 4.2 4.2 0 0 0 0-8.4z",
  bad: "M6 0.6L11.4 6 6 11.4 0.6 6z",
  stopped: "M3 3l6 6M9 3l-6 6",
};
const STOPPED = new Set(["cancelled", "deleted", "skipped"]);

/** A status in words, sentence case: "awaiting_approval" reads "Awaiting approval". */
export function statusLabel(status: string): string {
  const s = status.replace(/_/g, " ");
  return s.charAt(0).toUpperCase() + s.slice(1);
}

export function StatusPill({ status }: { status: string }) {
  const tone = STATUS_TONE[status] ?? "muted";
  const mark = STOPPED.has(status) ? "stopped" : tone;
  const filled = mark === "ok" || mark === "bad";
  return (
    <span className={`pill pill-${tone}`} data-status={status}>
      <svg
        aria-hidden="true"
        width="8"
        height="8"
        viewBox="0 0 12 12"
        fill={filled ? "currentColor" : "none"}
        stroke={filled ? "none" : "currentColor"}
        strokeWidth="1.6"
        strokeLinecap="round"
      >
        <path d={MARK[mark]} />
      </svg>
      {statusLabel(status)}
    </span>
  );
}

/** Marks a setting that ployd.toml owns; it is read-only in the dashboard. */
export function RepoBadge() {
  return (
    <span className="badge badge-repo" title="Change it in ployd.toml and push">
      <IconFile />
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
