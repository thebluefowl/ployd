// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { Fragment, type ReactNode } from "react";
import { Link } from "react-router";

import type { Me } from "../api.ts";
import { IconChevron } from "./icons.tsx";

export interface Crumb {
  label: string;
  to?: string;
}

/** The team a page belongs to, as the first crumb (none when unknown). */
export function teamCrumb(me: Me, teamId: string): Crumb[] {
  const team = me.memberships.find((m) => m.team.id === teamId)?.team;
  return team ? [{ label: team.name }] : [];
}

/**
 * The top of every page: small uppercase breadcrumbs, then the title with its
 * actions on the right and an optional line under it. Without a title the
 * last crumb is the page's heading, as on the design's Projects list.
 */
export function PageHeader({ crumbs, title, description, actions }: { crumbs: Crumb[]; title?: ReactNode; description?: ReactNode; actions?: ReactNode }) {
  const last = crumbs[crumbs.length - 1];
  const trail = (
    <nav className="crumbs" aria-label="Breadcrumb">
      {crumbs.slice(0, -1).map((c, i) => (
        <Fragment key={i}>
          {c.to ? <Link to={c.to}>{c.label}</Link> : <span>{c.label}</span>}
          <span className="sep">
            <IconChevron />
          </span>
        </Fragment>
      ))}
      {last &&
        (title ? (
          <span className="here" aria-current="page">
            {last.label}
          </span>
        ) : (
          <h1 aria-current="page">{last.label}</h1>
        ))}
    </nav>
  );
  return (
    <div className="page-header">
      {title ? (
        <>
          {trail}
          <div className="page-head">
            <div>
              <h1>{title}</h1>
              {description && <p className="page-desc">{description}</p>}
            </div>
            {actions}
          </div>
        </>
      ) : (
        <div className="page-head">
          {trail}
          {actions}
        </div>
      )}
    </div>
  );
}
