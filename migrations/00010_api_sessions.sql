-- SPDX-License-Identifier: AGPL-3.0-only
-- ployd-api (WP-03): dashboard sessions and the GitHub webhook deliveries
-- already handled.

-- +goose Up
-- A session is a random secret in the ployd_session cookie; only its
-- SHA-256 is stored, so a database dump does not hold usable sessions.
CREATE TABLE sessions (
    hash         bytea PRIMARY KEY,
    user_id      text NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    created_at   timestamptz NOT NULL DEFAULT now(),
    last_seen_at timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL
);
CREATE INDEX sessions_user ON sessions (user_id);
CREATE INDEX sessions_expires ON sessions (expires_at);

-- GitHub retries a delivery it thinks failed; recording its id in the same
-- transaction as the build it caused means a retried push never makes a
-- second build.
CREATE TABLE github_deliveries (
    id          text PRIMARY KEY,
    event       text NOT NULL,
    received_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX github_deliveries_received ON github_deliveries (received_at);

-- +goose Down
DROP TABLE github_deliveries;
DROP TABLE sessions;
