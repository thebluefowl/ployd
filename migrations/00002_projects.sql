-- SPDX-License-Identifier: AGPL-3.0-only
-- Projects and everything a deploy touches: environments, builds, releases,
-- env vars, domains, deploy hooks, share links.

-- +goose Up
CREATE TABLE projects (
    id                   text PRIMARY KEY CHECK (id ~ '^prj_[0-9a-z]{26}$'),
    team_id              text NOT NULL REFERENCES teams (id) ON DELETE RESTRICT,
    slug                 text NOT NULL UNIQUE CHECK (slug ~ '^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$'),
    name                 text NOT NULL,
    repo_owner           text NOT NULL,
    repo_name            text NOT NULL,
    repo_installation_id bigint NOT NULL,
    production_branch    text NOT NULL,
    root_directory       text NOT NULL DEFAULT '.',
    framework            text,
    workload             text,
    node_version         text,
    preview_mode         text NOT NULL DEFAULT 'pr' CHECK (preview_mode IN ('none', 'pr', 'branch')),
    preview_branch       text,
    auto_deploy_paused   boolean NOT NULL DEFAULT false,
    runtime_public_env   boolean NOT NULL DEFAULT false,
    protect_previews     boolean NOT NULL DEFAULT true,
    protect_production   boolean NOT NULL DEFAULT false,
    runtime_memory_mib   integer NOT NULL DEFAULT 512 CHECK (runtime_memory_mib >= 128),
    build_memory_mib     integer NOT NULL DEFAULT 4096 CHECK (build_memory_mib >= 1024),
    created_at           timestamptz NOT NULL DEFAULT now(),
    updated_at           timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX projects_team ON projects (team_id);
CREATE INDEX projects_repo ON projects (repo_installation_id, repo_owner, repo_name);

CREATE TABLE environments (
    id                 text PRIMARY KEY CHECK (id ~ '^env_[0-9a-z]{26}$'),
    project_id         text NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    kind               text NOT NULL CHECK (kind IN ('production', 'preview')),
    ref_branch         text,
    ref_pr             integer,
    hostname           text NOT NULL UNIQUE,
    state              text NOT NULL DEFAULT 'building'
                       CHECK (state IN ('building', 'running', 'sleeping', 'waking', 'queued', 'failed', 'deleted')),
    current_release_id text,
    last_request_at    timestamptz,
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX environments_project ON environments (project_id);
CREATE UNIQUE INDEX environments_one_production ON environments (project_id) WHERE kind = 'production';

CREATE TABLE builds (
    id                text PRIMARY KEY CHECK (id ~ '^bld_[0-9a-z]{26}$'),
    project_id        text NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    commit_sha        text NOT NULL CHECK (commit_sha ~ '^[0-9a-f]{40}$'),
    commit_message    text,
    branch            text NOT NULL,
    pr_number         integer,
    from_fork         boolean NOT NULL DEFAULT false,
    status            text NOT NULL DEFAULT 'queued'
                      CHECK (status IN ('awaiting_approval', 'queued', 'running', 'succeeded', 'failed', 'cancelled', 'skipped')),
    trigger           text NOT NULL CHECK (trigger IN ('push', 'pull_request', 'manual', 'promote', 'deploy_hook')),
    triggered_by      text,
    build_key         text,
    reused_release_id text,
    failure_reason    text,
    image_digest      text,
    created_at        timestamptz NOT NULL DEFAULT now(),
    started_at        timestamptz,
    finished_at       timestamptz
);
CREATE INDEX builds_project ON builds (project_id, id DESC);
CREATE INDEX builds_build_key ON builds (project_id, build_key) WHERE build_key IS NOT NULL;
CREATE INDEX builds_active ON builds (status) WHERE status IN ('queued', 'running');

CREATE TABLE releases (
    id                text PRIMARY KEY CHECK (id ~ '^rel_[0-9a-z]{26}$'),
    environment_id    text NOT NULL REFERENCES environments (id) ON DELETE CASCADE,
    build_id          text REFERENCES builds (id) ON DELETE SET NULL,
    source            text NOT NULL CHECK (source IN ('deploy', 'rollback', 'promote')),
    rolled_back_from  text REFERENCES releases (id) ON DELETE SET NULL,
    workload          text NOT NULL,
    resolved_config   jsonb NOT NULL DEFAULT '{}',
    env_snapshot_hash text,
    created_by        text,
    pinned            boolean NOT NULL DEFAULT false,
    created_at        timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX releases_environment ON releases (environment_id, id DESC);

ALTER TABLE environments
    ADD CONSTRAINT environments_current_release_fk
    FOREIGN KEY (current_release_id) REFERENCES releases (id) ON DELETE SET NULL;
ALTER TABLE builds
    ADD CONSTRAINT builds_reused_release_fk
    FOREIGN KEY (reused_release_id) REFERENCES releases (id) ON DELETE SET NULL;

-- value_encrypted is an internal/crypto/envelope sealed value, never plaintext.
CREATE TABLE env_vars (
    id              text PRIMARY KEY CHECK (id ~ '^var_[0-9a-z]{26}$'),
    project_id      text NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    key             text NOT NULL CHECK (key ~ '^[A-Za-z_][A-Za-z0-9_]*$'),
    value_encrypted bytea NOT NULL,
    kind            text NOT NULL CHECK (kind IN ('build', 'runtime', 'runtime_public')),
    scope           text NOT NULL CHECK (scope ~ '^(production|preview|branch:.+)$'),
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    updated_by      text,
    UNIQUE (project_id, key, scope)
);

CREATE TABLE domains (
    id                 text PRIMARY KEY CHECK (id ~ '^dom_[0-9a-z]{26}$'),
    project_id         text NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    environment_id     text NOT NULL REFERENCES environments (id) ON DELETE CASCADE,
    hostname           text NOT NULL UNIQUE,
    verification_state text NOT NULL DEFAULT 'pending_dns'
                       CHECK (verification_state IN ('pending_dns', 'pending_ownership', 'verified', 'error')),
    tls_state          text NOT NULL DEFAULT 'pending'
                       CHECK (tls_state IN ('pending', 'issued', 'error')),
    ownership_value    text NOT NULL,
    message            text,
    last_checked_at    timestamptz,
    created_at         timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX domains_project ON domains (project_id);

CREATE TABLE deploy_hooks (
    id         text PRIMARY KEY CHECK (id ~ '^hook_[0-9a-z]{26}$'),
    project_id text NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    name       text NOT NULL,
    branch     text NOT NULL,
    hash       bytea NOT NULL UNIQUE,
    created_by text REFERENCES users (id) ON DELETE SET NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX deploy_hooks_project ON deploy_hooks (project_id);

CREATE TABLE share_links (
    id             text PRIMARY KEY CHECK (id ~ '^shr_[0-9a-z]{26}$'),
    environment_id text NOT NULL REFERENCES environments (id) ON DELETE CASCADE,
    created_by     text REFERENCES users (id) ON DELETE SET NULL,
    expires_at     timestamptz NOT NULL,
    revoked_at     timestamptz,
    created_at     timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX share_links_environment ON share_links (environment_id);

-- +goose Down
DROP TABLE share_links;
DROP TABLE deploy_hooks;
DROP TABLE domains;
DROP TABLE env_vars;
ALTER TABLE builds DROP CONSTRAINT builds_reused_release_fk;
ALTER TABLE environments DROP CONSTRAINT environments_current_release_fk;
DROP TABLE releases;
DROP TABLE builds;
DROP TABLE environments;
DROP TABLE projects;
