// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import type { ButtonHTMLAttributes } from "react";

export type ButtonVariant = "secondary" | "primary" | "danger" | "ghost";

/** The class list for a button look, for links that act as buttons. */
export function buttonClass(variant: ButtonVariant = "secondary", size: "normal" | "small" = "normal", extra?: string): string {
  return ["btn", variant !== "secondary" && `btn-${variant}`, size === "small" && "btn-small", extra].filter(Boolean).join(" ");
}

/**
 * The one button. Primary is the light button (one per view), secondary the
 * outlined default, danger for deleting, ghost for quiet actions in a row.
 * type defaults to "button" so a button never submits a form by accident.
 */
export function Button({
  variant = "secondary",
  size = "normal",
  className,
  type = "button",
  ...rest
}: ButtonHTMLAttributes<HTMLButtonElement> & { variant?: ButtonVariant; size?: "normal" | "small" }) {
  return <button type={type} className={buttonClass(variant, size, className)} {...rest} />;
}
