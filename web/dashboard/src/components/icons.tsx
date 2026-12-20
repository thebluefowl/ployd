// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// The few line icons the shell and base components draw (16px grid, 1.4
// stroke, currentColor), as in the design. Decorative: always aria-hidden.
import type { ReactNode } from "react";

function Icon({ size = 16, children, fill }: { size?: number; children: ReactNode; fill?: boolean }) {
  return (
    <svg
      aria-hidden="true"
      width={size}
      height={size}
      viewBox="0 0 16 16"
      fill={fill ? "currentColor" : "none"}
      stroke={fill ? "none" : "currentColor"}
      strokeWidth="1.4"
      strokeLinecap="round"
      strokeLinejoin="round"
    >
      {children}
    </svg>
  );
}

export const Logo = () => (
  <svg
    aria-hidden="true"
    width="14"
    height="14"
    viewBox="0 0 14 14"
    fill="none"
    stroke="currentColor"
    strokeWidth="1.8"
    strokeLinecap="round"
    strokeLinejoin="round"
  >
    <path d="M2.5 9.5L7 3l4.5 6.5" />
    <path d="M4.5 11.5h5" />
  </svg>
);
export const IconProjects = () => (
  <Icon>
    <rect x="2" y="2" width="5" height="5" rx="1.2" />
    <rect x="9" y="2" width="5" height="5" rx="1.2" />
    <rect x="2" y="9" width="5" height="5" rx="1.2" />
    <rect x="9" y="9" width="5" height="5" rx="1.2" />
  </Icon>
);
export const IconMembers = () => (
  <Icon>
    <circle cx="6" cy="5.5" r="2.3" />
    <path d="M1.8 13.5c.4-2.4 2-3.7 4.2-3.7s3.8 1.3 4.2 3.7M10.8 3.4a2.3 2.3 0 010 4.2M12.3 10.2c1.1.5 1.7 1.6 1.9 3.3" />
  </Icon>
);
export const IconShield = () => (
  <Icon>
    <path d="M8 1.8l5 2v4c0 3-2.2 5.2-5 6.4-2.8-1.2-5-3.4-5-6.4v-4z" />
    <path d="M5.8 8l1.6 1.6 3-3.2" />
  </Icon>
);
export const IconDatabase = () => (
  <Icon>
    <ellipse cx="8" cy="3.8" rx="5" ry="1.8" />
    <path d="M3 3.8v8.4c0 1 2.2 1.8 5 1.8s5-.8 5-1.8V3.8M3 8c0 1 2.2 1.8 5 1.8s5-.8 5-1.8" />
  </Icon>
);
export const IconWorkflow = () => (
  <Icon>
    <rect x="1.8" y="2" width="4.4" height="3.6" rx="1" />
    <rect x="9.8" y="10.4" width="4.4" height="3.6" rx="1" />
    <path d="M4 5.6v2.6c0 .9.7 1.6 1.6 1.6h4.4M8.6 8.4l1.6 1.4-1.6 1.4" />
  </Icon>
);
export const IconGauge = () => (
  <Icon>
    <path d="M2.2 11.5a6 6 0 1111.6 0" />
    <path d="M8 10l2.6-3.4" />
  </Icon>
);
export const IconKey = () => (
  <Icon>
    <circle cx="5.5" cy="10.5" r="3" />
    <path d="M7.7 8.3L13.5 2.5M11 5l1.8 1.8M9.6 6.4l1.4 1.4" />
  </Icon>
);
export const IconPlus = () => (
  <Icon size={12}>
    <path d="M8 3v10M3 8h10" />
  </Icon>
);
export const IconUpload = () => (
  <Icon>
    <path d="M8 11V3M4.5 6.5L8 3l3.5 3.5M3 13h10" />
  </Icon>
);
export const IconFile = () => (
  <svg aria-hidden="true" width="11" height="11" viewBox="0 0 12 12" fill="none" stroke="currentColor" strokeWidth="1.4">
    <path d="M3 1.5h4l2.5 2.5v6.5h-6.5z" />
  </svg>
);
export const IconUpDown = () => (
  <svg
    aria-hidden="true"
    width="12"
    height="12"
    viewBox="0 0 12 12"
    fill="none"
    stroke="currentColor"
    strokeWidth="1.5"
    strokeLinecap="round"
    strokeLinejoin="round"
  >
    <path d="M3.5 4.5L6 2l2.5 2.5M3.5 7.5L6 10l2.5-2.5" />
  </svg>
);
export const IconChevron = () => (
  <svg
    aria-hidden="true"
    width="8"
    height="8"
    viewBox="0 0 8 8"
    fill="none"
    stroke="currentColor"
    strokeWidth="1.3"
    strokeLinecap="round"
    strokeLinejoin="round"
  >
    <path d="M3 1.5L5.5 4 3 6.5" />
  </svg>
);
