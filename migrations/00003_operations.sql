-- SPDX-License-Identifier: AGPL-3.0-only
-- Jobs, external database connections, workflows and alerts. Workflow and
-- alert tables exist now so later packages (Phase 3+) only add columns; their
-- repositories in internal/db are minimal.

-- +goose Up
CREATE TABLE jobs (
    id              text PRIMARY KEY CHECK (id ~ '^job_[0-9a-z]{26}$'),
    project_id      text NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    name            text NOT NULL CHECK (name ~ '^[a-z0-9]([a-z0-9-]{0,50}[a-z0-9])?$'),
    type            text NOT NULL CHECK (type IN ('http', 'command')),
    schedule        text,
    time_zone       text NOT NULL DEFAULT 'UTC',
    path            text,
    method          text NOT NULL DEFAULT 'GET' CHECK (method IN ('GET', 'POST')),
    command         text,
    timeout_seconds integer NOT NULL DEFAULT 300 CHECK (timeout_seconds >= 1),
    retries         integer NOT NULL DEFAULT 0 CHECK (retries BETWEEN 0 AND 5),
    enabled         boolean NOT NULL DEFAULT true,
    defined_in_repo boolean NOT NULL DEFAULT false,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    UNIQUE (project_id, name)
);

CREATE TABLE job_runs (
    id             text PRIMARY KEY CHECK (id ~ '^run_[0-9a-z]{26}$'),
    job_id         text NOT NULL REFERENCES jobs (id) ON DELETE CASCADE,
    release_id     text REFERENCES releases (id) ON DELETE SET NULL,
    status         text NOT NULL DEFAULT 'running'
                   CHECK (status IN ('running', 'succeeded', 'failed', 'timed_out', 'skipped_overlap')),
    trigger        text NOT NULL CHECK (trigger IN ('schedule', 'manual', 'workflow', 'catch_up')),
    started_by     text,
    started_at     timestamptz NOT NULL DEFAULT now(),
    finished_at    timestamptz,
    exit_code      integer,
    http_status    integer,
    response_bytes bigint
);
CREATE INDEX job_runs_job ON job_runs (job_id, id DESC);

-- url_encrypted is an internal/crypto/envelope sealed value.
CREATE TABLE db_connections (
    id              text PRIMARY KEY CHECK (id ~ '^dbc_[0-9a-z]{26}$'),
    team_id         text NOT NULL REFERENCES teams (id) ON DELETE CASCADE,
    name            text NOT NULL,
    engine          text NOT NULL,
    url_encrypted   bytea NOT NULL,
    tls_mode        text NOT NULL DEFAULT 'require',
    last_check_at   timestamptz,
    last_check_ok   boolean,
    last_check_note text,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    UNIQUE (team_id, name)
);

CREATE TABLE project_db_links (
    project_id       text NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    db_connection_id text NOT NULL REFERENCES db_connections (id) ON DELETE CASCADE,
    env_var_name     text NOT NULL CHECK (env_var_name ~ '^[A-Za-z_][A-Za-z0-9_]*$'),
    scopes           text[] NOT NULL DEFAULT '{}',
    created_at       timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (project_id, db_connection_id, env_var_name)
);

CREATE TABLE workflows (
    id         text PRIMARY KEY CHECK (id ~ '^wf_[0-9a-z]{26}$'),
    team_id    text NOT NULL REFERENCES teams (id) ON DELETE CASCADE,
    name       text NOT NULL,
    graph      jsonb NOT NULL DEFAULT '{}',
    trigger    jsonb NOT NULL DEFAULT '{}',
    enabled    boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX workflows_team ON workflows (team_id);

CREATE TABLE workflow_runs (
    id          text PRIMARY KEY CHECK (id ~ '^wfr_[0-9a-z]{26}$'),
    workflow_id text NOT NULL REFERENCES workflows (id) ON DELETE CASCADE,
    status      text NOT NULL DEFAULT 'running',
    input       jsonb NOT NULL DEFAULT '{}',
    output      jsonb,
    started_at  timestamptz NOT NULL DEFAULT now(),
    finished_at timestamptz
);
CREATE INDEX workflow_runs_workflow ON workflow_runs (workflow_id, id DESC);

CREATE TABLE step_runs (
    id              bigserial PRIMARY KEY,
    workflow_run_id text NOT NULL REFERENCES workflow_runs (id) ON DELETE CASCADE,
    step            text NOT NULL,
    status          text NOT NULL DEFAULT 'running',
    input           jsonb,
    output          jsonb,
    started_at      timestamptz NOT NULL DEFAULT now(),
    finished_at     timestamptz
);
CREATE INDEX step_runs_run ON step_runs (workflow_run_id);

CREATE TABLE alert_rules (
    id         text PRIMARY KEY CHECK (id ~ '^alr_[0-9a-z]{26}$'),
    team_id    text NOT NULL REFERENCES teams (id) ON DELETE CASCADE,
    project_id text REFERENCES projects (id) ON DELETE CASCADE,
    name       text NOT NULL,
    expression text NOT NULL,
    threshold  double precision,
    channel    jsonb NOT NULL DEFAULT '{}',
    enabled    boolean NOT NULL DEFAULT true,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE alert_events (
    id            bigserial PRIMARY KEY,
    alert_rule_id text NOT NULL REFERENCES alert_rules (id) ON DELETE CASCADE,
    fired_at      timestamptz NOT NULL DEFAULT now(),
    resolved_at   timestamptz,
    details       jsonb NOT NULL DEFAULT '{}'
);
CREATE INDEX alert_events_rule ON alert_events (alert_rule_id, fired_at DESC);

-- +goose Down
DROP TABLE alert_events;
DROP TABLE alert_rules;
DROP TABLE step_runs;
DROP TABLE workflow_runs;
DROP TABLE workflows;
DROP TABLE project_db_links;
DROP TABLE db_connections;
DROP TABLE job_runs;
DROP TABLE jobs;
