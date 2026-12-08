-- SPDX-License-Identifier: AGPL-3.0-only
-- People, teams, RBAC roles, memberships, API tokens and install settings.
-- IDs are "<prefix>_<lowercase ULID>" (contracts/README.md); the CHECKs keep
-- a wrong prefix out of the table.

-- +goose Up
CREATE TABLE users (
    id               text PRIMARY KEY CHECK (id ~ '^usr_[0-9a-z]{26}$'),
    email            text,
    name             text NOT NULL,
    github_login     text,
    avatar_url       text,
    is_install_admin boolean NOT NULL DEFAULT false,
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX users_email_key ON users (lower(email)) WHERE email IS NOT NULL;
CREATE UNIQUE INDEX users_github_login_key ON users (lower(github_login)) WHERE github_login IS NOT NULL;

CREATE TABLE teams (
    id         text PRIMARY KEY CHECK (id ~ '^team_[0-9a-z]{26}$'),
    slug       text NOT NULL UNIQUE CHECK (slug ~ '^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$'),
    name       text NOT NULL,
    namespace  text NOT NULL UNIQUE,
    quota      jsonb NOT NULL DEFAULT '{}',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- A team's roles (RBAC, main tab "Roles and permissions"). permissions holds
-- names from contracts/permissions.yaml; their meaning belongs to
-- internal/authz. template says which default the role was seeded from
-- (owner, developer, viewer) or custom for a role a team made.
CREATE TABLE roles (
    id          text PRIMARY KEY CHECK (id ~ '^rol_[0-9a-z]{26}$'),
    team_id     text NOT NULL REFERENCES teams (id) ON DELETE CASCADE,
    name        text NOT NULL CHECK (length(name) BETWEEN 1 AND 100),
    template    text NOT NULL DEFAULT 'custom' CHECK (template IN ('owner', 'developer', 'viewer', 'custom')),
    permissions text[] NOT NULL DEFAULT '{}' CHECK (array_position(permissions, NULL) IS NULL),
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    UNIQUE (team_id, name),
    -- Target of the composite FKs below: a membership or token can only use
    -- a role of its own team.
    UNIQUE (team_id, id)
);
-- At most one role per default template in a team.
CREATE UNIQUE INDEX roles_template ON roles (team_id, template) WHERE template <> 'custom';

-- One role per user per team, optionally limited to some of the team's
-- projects (project_ids empty = every project).
CREATE TABLE memberships (
    user_id     text NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    team_id     text NOT NULL REFERENCES teams (id) ON DELETE CASCADE,
    role_id     text NOT NULL,
    project_ids text[] NOT NULL DEFAULT '{}' CHECK (array_position(project_ids, NULL) IS NULL),
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, team_id),
    FOREIGN KEY (team_id, role_id) REFERENCES roles (team_id, id) ON DELETE RESTRICT
);
CREATE INDEX memberships_team ON memberships (team_id);
CREATE INDEX memberships_role ON memberships (role_id);

-- Team API tokens. Only a hash of the secret is stored; prefix is its first
-- characters, shown so people can recognise a token.
CREATE TABLE api_tokens (
    id           text PRIMARY KEY CHECK (id ~ '^tok_[0-9a-z]{26}$'),
    team_id      text NOT NULL REFERENCES teams (id) ON DELETE CASCADE,
    name         text NOT NULL,
    prefix       text NOT NULL DEFAULT '',
    hash         bytea NOT NULL UNIQUE,
    role_id      text NOT NULL,
    created_by   text REFERENCES users (id) ON DELETE SET NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    last_used_at timestamptz,
    expires_at   timestamptz,
    FOREIGN KEY (team_id, role_id) REFERENCES roles (team_id, id) ON DELETE RESTRICT
);
CREATE INDEX api_tokens_team ON api_tokens (team_id);

-- Singleton, mirrored to the PloydConfig CR. platformAdmins is not here: it
-- lives only in PloydConfig spec.platformAdmins.
CREATE TABLE install_settings (
    id                        boolean PRIMARY KEY DEFAULT true CHECK (id),
    main_domain               text,
    preview_domain            text,
    max_previews              integer NOT NULL DEFAULT 10 CHECK (max_previews >= 0),
    preview_idle_minutes      integer NOT NULL DEFAULT 15 CHECK (preview_idle_minutes >= 1),
    preview_when_full         text NOT NULL DEFAULT 'sleep_lru' CHECK (preview_when_full IN ('sleep_lru', 'queue')),
    sign_in                   jsonb NOT NULL DEFAULT '{}',
    oidc                      jsonb NOT NULL DEFAULT '{}',
    oidc_client_secret_encrypted bytea,
    updated_at                timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE install_settings;
DROP TABLE api_tokens;
DROP TABLE memberships;
DROP TABLE roles;
DROP TABLE teams;
DROP TABLE users;
