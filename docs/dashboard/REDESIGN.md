<!-- SPDX-License-Identifier: AGPL-3.0-only -->
# Dashboard redesign

The dashboard (`web/dashboard`) is being rebuilt to match the owner's UI
design ("Deploy platform UI", a Claude Design canvas). This file is the plan:
what the design holds, where each screen lands in the current app, and the
order of the pull requests. The design's sample data is not copied: the app
keeps its own mock data (acme, example.com).

Rules that hold for every slice:

- Dark theme only, as the design draws it. Colours live in CSS custom
  properties in `src/styles.css`, so a light theme later is one more block of
  values, not a rewrite. Geist is named in the font stack but not downloaded
  (installs may be offline); the system font stands in until it is bundled.
- Personal API tokens move from the top bar to the account menu at the foot
  of the sidebar; the design has no menu entry for them.
- Every corner is 4px (2px only inside a 4px item, such as a menu row).
- Choices are grouped radio lists: one bordered group, a row per option, and
  an option's own fields nested inside that option, never elsewhere on the page.
- Settings that come from `ployd.toml` are read-only and carry the
  "Defined in ployd.toml" badge.
- Preview hostnames are one level deep: `admin-console-pr-42.apps.<domain>`.
- What the API cannot back yet is left out or shown disabled with the reason.
  Nothing is faked with sample numbers.
- No API or contract changes in these slices.

## Screens in the design and where they land

| Design screen | Current page |
| --- | --- |
| Sidebar, page header, project tabs, status pill, list, choice card (components) | `App.tsx` shell, `ProjectLayout.tsx`, `components/` |
| Projects (list and cards layouts), Projects empty | `pages/Projects.tsx` |
| New project 1 Repository, 2 Configure, 3 Database, 4 Secrets | `pages/NewProject.tsx` |
| Build in progress and first deploy, Failed deployment (run header, step list, log lines) | `pages/BuildLog.tsx` |
| Project, auto-deploy paused after a rollback | `pages/Deployments.tsx`, `pages/Previews.tsx` |
| Project variables and secrets | `pages/EnvVars.tsx` |
| Jobs, scheduled and scripts | `pages/Jobs.tsx` (command jobs: the in-flight PR) |
| Project settings: Previews; Routing and caching | `pages/Settings.tsx` |
| Team domains | `pages/Domains.tsx` (per project today) |
| Team: members, activity, limits | `pages/Team.tsx`, `pages/Tokens.tsx` |
| Control plane: people, platform admins, teams, platform | `pages/admin/*` |
| Databases | the in-flight databases PR's page |
| First-run setup | none yet (`/install` exists in the API) |
| Observability, Project logs, Workflows | none (no API) |

## Slices, in order

Each is one pull request of at most about 800 changed lines.

1. **Shell and design system.** Tokens, type, layout, the sidebar (team
   switcher, menu, account menu), page header with breadcrumbs, and base
   components: button, input/field, badge, status pill, table, grouped radio
   list, empty state, page header. Existing pages pick them up through the
   shared CSS classes; markup changes only where a component drops in.
2. **Projects list.** The design's List: status filter, search (hidden at 5
   or fewer), fixed pagination bar, row status pills, the first-run empty state.
3. **New project.** Step column (Repository, Configure, Secrets; the Database
   step joins once the databases PR lands), repository picker as a grouped
   radio list, app picker as choice cards, footer actions.
4. **Builds.** Run header, step side list, log lines with warn/error bands,
   failure summary, cancel; used for both a running and a failed build.
5. **Project overview.** Project title (address, repo, branch, framework),
   the design's tab bar, deployments list with the paused-auto-deploy banner,
   previews with wake, share, promote.
6. **Variables and secrets, and Jobs.** The variables table with kind and
   scope, import of a .env, reveal dialog; jobs table, recent runs with the
   run log.
7. **Settings and domains.** Settings section menu, Previews as a grouped
   radio list with nested branch field, Routing and caching read-only from
   `ployd.toml`, project domains with DNS instructions; a team Domains page
   built from the per-project lists.
8. **Team and control plane.** Members with role selects, roles, tokens,
   activity from `/events`, limits from `/teams/{team}/quota`; the control
   plane's people, teams and limits, platform settings, read-only admin list.
9. **Screens with no design.** Databases (after its PR), first-run setup,
   monorepo remote cache, upgrades, in the same style.

## Screens with no design

- **Monorepo cache** (WP-24): a card under project Settings > Build showing
  `root` and `watch` from `ployd.toml` with the badge, and the team's remote
  cache endpoint and token use on the team Settings page. Usage numbers only
  if the API reports them.
- **Upgrades** (WP-33): a Platform section in the control plane with the
  running version, the last upgrade and its notes, read-only (upgrades run
  with Helm, not from the dashboard).
- Both reuse the page header, panels, tables, badges and empty state.

## In the design, not backed by the API yet

Left out until the API exists, not drawn with sample data:

- Observability (requests, error rate, p95 charts, slow routes, alerts) and
  the project Logs tab (runtime logs; only build logs exist).
- Workflows (the whole builder).
- The builder bar on Projects (builder state, build cache usage) and the
  project stat strip (memory, CPU).
- Preview thumbnails in the cards layout: cards show text only.
- "Moving from Vercel" import on New project.
- Databases until its PR lands; the menu entry appears with it.
- Team "Settings" in the sidebar has no page yet; it arrives with slice 8
  (team name through `updateTeam`).
- The "Docs" menu entry, until an install has a documentation address to
  point it at.
