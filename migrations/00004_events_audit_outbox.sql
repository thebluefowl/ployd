-- SPDX-License-Identifier: AGPL-3.0-only
-- History: events (contracts/events.schema.json rows, announced with NOTIFY
-- ployd_events), the append-only audit log, and the outbox the reconciler
-- reads to project Postgres rows into CRs.

-- +goose Up
-- No foreign keys: events outlive the objects they mention.
CREATE TABLE events (
    seq            bigint GENERATED ALWAYS AS IDENTITY UNIQUE,
    id             text PRIMARY KEY CHECK (id ~ '^evt_[0-9a-z]{26}$'),
    type           text NOT NULL,
    occurred_at    timestamptz NOT NULL DEFAULT now(),
    team_id        text NOT NULL,
    project_id     text,
    environment_id text,
    actor          jsonb NOT NULL CHECK (jsonb_typeof(actor) = 'object' AND actor ? 'type'),
    trigger        jsonb,
    data           jsonb NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(data) = 'object')
);
CREATE INDEX events_team_seq ON events (team_id, seq);
CREATE INDEX events_project_seq ON events (project_id, seq) WHERE project_id IS NOT NULL;

-- +goose StatementBegin
CREATE FUNCTION events_notify() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_notify('ployd_events', NEW.id);
    RETURN NULL;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER events_notify AFTER INSERT ON events
    FOR EACH ROW EXECUTE FUNCTION events_notify();

CREATE TABLE audit_events (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    at          timestamptz NOT NULL DEFAULT now(),
    actor_type  text NOT NULL CHECK (actor_type IN ('user', 'token', 'platform_admin', 'github', 'system', 'workflow')),
    actor_id    text,
    team_id     text,
    action      text NOT NULL,
    target_type text NOT NULL DEFAULT '',
    target_id   text NOT NULL DEFAULT '',
    details     jsonb NOT NULL DEFAULT '{}'
);
CREATE INDEX audit_events_team ON audit_events (team_id, id DESC);

-- Append-only: refuse UPDATE, DELETE and TRUNCATE. (A retention job, if one
-- is ever needed, drops this trigger inside its own migration.)
-- +goose StatementBegin
CREATE FUNCTION audit_events_append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'audit_events is append-only' USING ERRCODE = 'insufficient_privilege';
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER audit_events_no_update BEFORE UPDATE OR DELETE ON audit_events
    FOR EACH ROW EXECUTE FUNCTION audit_events_append_only();
CREATE TRIGGER audit_events_no_truncate BEFORE TRUNCATE ON audit_events
    FOR EACH STATEMENT EXECUTE FUNCTION audit_events_append_only();

-- Written in the same transaction as the row it names; the reconciler claims
-- unprocessed rows (FOR UPDATE SKIP LOCKED) and projects them into CRs.
CREATE TABLE outbox (
    id           bigserial PRIMARY KEY,
    kind         text NOT NULL,
    object_id    text NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    processed_at timestamptz
);
CREATE INDEX outbox_pending ON outbox (id) WHERE processed_at IS NULL;

-- +goose Down
DROP TABLE outbox;
DROP TABLE audit_events;
DROP FUNCTION audit_events_append_only();
DROP TABLE events;
DROP FUNCTION events_notify();
