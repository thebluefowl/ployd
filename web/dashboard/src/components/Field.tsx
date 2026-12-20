// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { type InputHTMLAttributes, type ReactNode, useId } from "react";

/**
 * A labelled text input with an optional hint and error under it; both are
 * tied to the input with aria-describedby, and an error sets aria-invalid.
 */
export function TextField({
  label,
  hint,
  error,
  mono,
  ...input
}: Omit<InputHTMLAttributes<HTMLInputElement>, "id"> & { label: ReactNode; hint?: ReactNode; error?: ReactNode; mono?: boolean }) {
  const id = useId();
  const described = [hint && `${id}-hint`, error && `${id}-error`].filter(Boolean).join(" ") || undefined;
  return (
    <div className="field">
      <label htmlFor={id}>{label}</label>
      <input
        id={id}
        type="text"
        {...input}
        className={[mono && "mono", input.className].filter(Boolean).join(" ") || undefined}
        aria-describedby={described}
        aria-invalid={error ? true : undefined}
      />
      {hint && (
        <p className="field-hint" id={`${id}-hint`}>
          {hint}
        </p>
      )}
      {error && (
        <p className="field-error" id={`${id}-error`}>
          {error}
        </p>
      )}
    </div>
  );
}
