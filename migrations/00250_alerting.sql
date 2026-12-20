-- SPDX-License-Identifier: AGPL-3.0-only
-- WP-20 b: metric alert rules and notification channels.
--
-- alert_rules.expression      the named series the rule watches (internal/metricsq),
--                             never PromQL; ployd-operator turns the row into a
--                             Prometheus rule (outbox kind "alert_rules").
-- alert_rules.environment_id  the environment the rule is scoped to.
-- alert_rules.firing_since    set by ployd-api when Prometheus reports the rule firing
--                             and cleared when it resolves (alert.fired / alert.resolved
--                             are emitted on those changes only).
-- notification_channels       where a firing or resolved alert is sent: email, slack or
--                             webhook. target (an address list or a URL) is sealed.

-- +goose Up
ALTER TABLE alert_rules
    ADD COLUMN environment_id text REFERENCES environments (id) ON DELETE CASCADE,
    ADD COLUMN op text NOT NULL DEFAULT 'gt' CHECK (op IN ('gt', 'lt')),
    ADD COLUMN for_seconds integer NOT NULL DEFAULT 60 CHECK (for_seconds BETWEEN 0 AND 86400),
    ADD COLUMN severity text NOT NULL DEFAULT 'warning' CHECK (severity IN ('info', 'warning', 'critical')),
    ADD COLUMN channel_ids text[] NOT NULL DEFAULT '{}',
    ADD COLUMN firing_since timestamptz;
CREATE INDEX alert_rules_environment ON alert_rules (environment_id);

CREATE TABLE notification_channels (
    id         text PRIMARY KEY CHECK (id ~ '^nch_[0-9a-z]{26}$'),
    team_id    text NOT NULL REFERENCES teams (id) ON DELETE CASCADE,
    name       text NOT NULL CHECK (name ~ '^[a-z0-9]([a-z0-9-]{0,50}[a-z0-9])?$'),
    kind       text NOT NULL CHECK (kind IN ('email', 'slack', 'webhook')),
    target     bytea NOT NULL,
    created_by text,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (team_id, name)
);

-- +goose Down
DROP TABLE notification_channels;
DROP INDEX alert_rules_environment;
ALTER TABLE alert_rules
    DROP COLUMN firing_since,
    DROP COLUMN channel_ids,
    DROP COLUMN severity,
    DROP COLUMN for_seconds,
    DROP COLUMN op,
    DROP COLUMN environment_id;
