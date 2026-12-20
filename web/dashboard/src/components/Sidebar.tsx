// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// The app's left column (docs/dashboard/REDESIGN.md): the brand, the team
// switcher, the menu, and the account menu at the foot. Only pages that
// exist are listed; the design's Domains and Activity entries arrive with
// their pages.
import { type ReactNode, useEffect, useRef, useState } from "react";
import { Link, NavLink, useLocation } from "react-router";

import type { Me } from "../api.ts";
import { IconDatabase, IconGauge, IconKey, IconMembers, IconProjects, IconShield, IconUpDown, IconWorkflow, Logo } from "./icons.tsx";

/** Open state for a small menu that closes on Escape or a click outside it. */
function usePopover() {
  const [open, setOpen] = useState(false);
  const ref = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!open) return;
    const onDown = (e: MouseEvent) => ref.current && !ref.current.contains(e.target as Node) && setOpen(false);
    const onKey = (e: KeyboardEvent) => e.key === "Escape" && setOpen(false);
    document.addEventListener("mousedown", onDown);
    document.addEventListener("keydown", onKey);
    return () => {
      document.removeEventListener("mousedown", onDown);
      document.removeEventListener("keydown", onKey);
    };
  }, [open]);
  return { open, setOpen, ref };
}

const initials = (s: string) =>
  s
    .split(/[\s._-]+/)
    .filter(Boolean)
    .slice(0, 2)
    .map((w) => w.charAt(0))
    .join("") || "?";

export function TeamSwitcher({ me, teamId, onPick }: { me: Me; teamId: string; onPick: (id: string) => void }) {
  const { open, setOpen, ref } = usePopover();
  const current = me.memberships.find((m) => m.team.id === teamId);
  if (!current) return null;
  return (
    <div className="popover-anchor" ref={ref}>
      <button type="button" className="switcher" aria-label={`Switch team, current: ${current.team.name}`} aria-expanded={open} onClick={() => setOpen(!open)}>
        <span className="switcher-name">
          <span className="initial" aria-hidden="true">
            {current.team.name.charAt(0)}
          </span>
          <span>{current.team.name}</span>
          <span className="role-hint">{current.roleName}</span>
        </span>
        <IconUpDown />
      </button>
      {open && (
        <div className="popover popover-below">
          <span className="popover-title">Your teams</span>
          {me.memberships.map((m) => (
            <button
              key={m.team.id}
              type="button"
              className="menu-item"
              aria-pressed={m.team.id === teamId}
              onClick={() => {
                onPick(m.team.id);
                setOpen(false);
              }}
            >
              <span className="initial" aria-hidden="true">
                {m.team.name.charAt(0)}
              </span>
              <span className="grow">{m.team.name}</span>
              <span className="role-hint">{m.roleName}</span>
            </button>
          ))}
          <span className="popover-foot">An admin adds you to teams.</span>
        </div>
      )}
    </div>
  );
}

function AccountMenu({ me, onSignOut }: { me: Me; onSignOut: () => void }) {
  const { open, setOpen, ref } = usePopover();
  const login = me.user.githubLogin ?? me.user.email ?? "";
  return (
    <div className="account popover-anchor" ref={ref}>
      {open && (
        <div className="popover popover-above">
          <Link className="menu-item" to="/tokens" onClick={() => setOpen(false)}>
            <IconKey />
            API tokens
          </Link>
          <button type="button" className="menu-item" onClick={onSignOut}>
            Sign out
          </button>
        </div>
      )}
      <button type="button" className="account-button" aria-label="Account menu" aria-expanded={open} onClick={() => setOpen(!open)}>
        <span className="avatar" aria-hidden="true">
          {initials(me.user.name || login)}
        </span>
        <span className="account-who">
          <span>{me.user.name}</span>
          {login && <span className="muted small">{login}</span>}
        </span>
      </button>
    </div>
  );
}

/** A menu entry; `active` overrides the route match (Projects covers every project page). */
function Item({ to, icon, active, count, children }: { to: string; icon: ReactNode; active?: boolean; count?: number; children: ReactNode }) {
  const body = (
    <>
      {icon}
      <span className="nav-label">{children}</span>
      {count !== undefined && <span className="nav-count">{count}</span>}
    </>
  );
  if (active === undefined) return <NavLink to={to}>{body}</NavLink>;
  return (
    <Link to={to} className={active ? "active" : undefined} aria-current={active ? "page" : undefined}>
      {body}
    </Link>
  );
}

export function Sidebar({
  me,
  teamId,
  onPickTeam,
  onSignOut,
  projectCount,
}: {
  me: Me;
  teamId: string;
  onPickTeam: (id: string) => void;
  onSignOut: () => void;
  projectCount?: number;
}) {
  const { pathname } = useLocation();
  const inProjects = pathname === "/" || pathname === "/new" || pathname.startsWith("/projects/");
  return (
    <div className="sidebar-col">
      <aside className="sidebar">
        <Link to="/" className="brand">
          <span className="brand-mark">
            <Logo />
          </span>
          Ployd
        </Link>
        <TeamSwitcher me={me} teamId={teamId} onPick={onPickTeam} />
        <nav className="nav" aria-label="Main">
          <Item to="/" icon={<IconProjects />} active={inProjects} count={projectCount}>
            Projects
          </Item>
          {me.memberships.length > 0 && (
            <>
              <div className="nav-group" aria-hidden="true">
                Team
              </div>
              <Item to="/team" icon={<IconMembers />}>
                Members
              </Item>
              <Item to="/databases" icon={<IconDatabase />}>
                Databases
              </Item>
              <Item to="/workflows" icon={<IconWorkflow />}>
                Workflows
              </Item>
              <Item to="/usage" icon={<IconGauge />}>
                Usage
              </Item>
            </>
          )}
          {me.platformAdmin && (
            <>
              <div className="nav-group" aria-hidden="true">
                Platform
              </div>
              <Item to="/admin" icon={<IconShield />}>
                Control plane
              </Item>
            </>
          )}
        </nav>
        <AccountMenu me={me} onSignOut={onSignOut} />
      </aside>
    </div>
  );
}
