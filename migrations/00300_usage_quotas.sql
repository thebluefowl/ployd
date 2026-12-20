-- SPDX-License-Identifier: AGPL-3.0-only
-- WP-22: usage, quotas and the audit log viewer.
--
-- builds.queue_reason     why a queued build waits (a team build-minute or concurrent-build
--                         limit); ployd-build sets and clears it, the API shows it.
-- usage_warnings          one row per team, calendar month, metric and threshold already
--                         announced with a usage.warning event, so each is sent once.

-- +goose Up
ALTER TABLE builds ADD COLUMN queue_reason text;
CREATE TABLE usage_warnings (
    team_id   text NOT NULL REFERENCES teams (id) ON DELETE CASCADE,
    period    text NOT NULL,
    metric    text NOT NULL,
    threshold integer NOT NULL,
    at        timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (team_id, period, metric, threshold)
);
CREATE INDEX audit_events_action ON audit_events (action, id DESC);
CREATE INDEX audit_events_actor ON audit_events (actor_id, id DESC);

-- +goose Down
DROP INDEX audit_events_actor;
DROP INDEX audit_events_action;
DROP TABLE usage_warnings;
ALTER TABLE builds DROP COLUMN queue_reason;
