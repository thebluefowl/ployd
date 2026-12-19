// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// A grouped radio list: one bordered group, one row per option with its
// description, and any option-specific controls nested inside the chosen
// row rather than floating elsewhere on the page.
import type { ReactNode } from "react";

export interface RadioOption<T extends string> {
  value: T;
  label: string;
  description?: ReactNode;
  /** Shown inside the option while it is selected. */
  nested?: ReactNode;
}

export function RadioGroup<T extends string>({
  name,
  label,
  value,
  options,
  onChange,
  disabled,
}: {
  name: string;
  label: string;
  value: T;
  options: RadioOption<T>[];
  onChange: (v: T) => void;
  disabled?: boolean;
}) {
  return (
    <fieldset className="radio-group" disabled={disabled}>
      <legend>{label}</legend>
      <div className="radio-list">
        {options.map((o) => (
          <div key={o.value} className={`radio-item${o.value === value ? " checked" : ""}`}>
            <label>
              <input type="radio" name={name} value={o.value} checked={o.value === value} onChange={() => onChange(o.value)} />
              <span>
                <span className="radio-label">{o.label}</span>
                {o.description && <span className="radio-desc">{o.description}</span>}
              </span>
            </label>
            {o.value === value && o.nested && <div className="radio-nested">{o.nested}</div>}
          </div>
        ))}
      </div>
    </fieldset>
  );
}
