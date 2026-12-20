-- SPDX-License-Identifier: AGPL-3.0-only
-- WP-25a: workflow engine, triggers and retries.
--
-- workflows.graph    {"steps": [...]} (the ordered steps); workflows.trigger
--                    is the trigger; version counts definition changes.
-- workflow_runs      run a snapshot of the definition (definition, version) so
--                    editing a workflow never changes a run in flight;
--                    dedupe_key makes event and cron triggers at-least-once
--                    without duplicate runs.
-- step_runs          one row per step attempt (attempt counts from 1); inputs,
--                    outputs and errors are stored with secrets redacted.
-- workflow_secrets   sealed with internal/crypto/envelope.

-- +goose Up
ALTER TABLE workflows
    ADD COLUMN version integer NOT NULL DEFAULT 1,
    ADD CONSTRAINT workflows_team_name UNIQUE (team_id, name);

ALTER TABLE workflow_runs
    ADD COLUMN version integer NOT NULL DEFAULT 1,
    ADD COLUMN definition jsonb NOT NULL DEFAULT '{}',
    ADD COLUMN trigger_kind text NOT NULL DEFAULT 'manual'
        CHECK (trigger_kind IN ('webhook', 'event', 'cron', 'manual')),
    ADD COLUMN dedupe_key text,
    ADD COLUMN error text;
CREATE UNIQUE INDEX workflow_runs_dedupe ON workflow_runs (workflow_id, dedupe_key) WHERE dedupe_key IS NOT NULL;

ALTER TABLE step_runs
    ADD COLUMN attempt integer NOT NULL DEFAULT 1,
    ADD COLUMN error text;
CREATE UNIQUE INDEX step_runs_attempt ON step_runs (workflow_run_id, step, attempt);

CREATE TABLE workflow_secrets (
    workflow_id     text NOT NULL REFERENCES workflows (id) ON DELETE CASCADE,
    name            text NOT NULL CHECK (name ~ '^[A-Za-z_][A-Za-z0-9_]{0,63}$'),
    value_encrypted bytea NOT NULL,
    PRIMARY KEY (workflow_id, name)
);

-- +goose Down
DROP TABLE workflow_secrets;
DROP INDEX step_runs_attempt;
ALTER TABLE step_runs DROP COLUMN error, DROP COLUMN attempt;
DROP INDEX workflow_runs_dedupe;
ALTER TABLE workflow_runs DROP COLUMN error, DROP COLUMN dedupe_key, DROP COLUMN trigger_kind,
    DROP COLUMN definition, DROP COLUMN version;
ALTER TABLE workflows DROP CONSTRAINT workflows_team_name, DROP COLUMN version;
