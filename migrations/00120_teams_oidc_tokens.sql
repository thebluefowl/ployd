-- SPDX-License-Identifier: AGPL-3.0-only
-- WP-18 a, b, e: OIDC identities, personal API tokens, and a payload on
-- outbox rows (the `team` kind carries {id, slug, deleted}, because a
-- deleted team's row is gone by the time the operator reads the outbox).

-- +goose Up
-- An OIDC account is identified by its issuer and subject, never by its
-- email (an email can be reassigned at the provider).
ALTER TABLE users ADD COLUMN oidc_issuer text;
ALTER TABLE users ADD COLUMN oidc_subject text;
ALTER TABLE users ADD CONSTRAINT users_oidc_both CHECK ((oidc_issuer IS NULL) = (oidc_subject IS NULL));
CREATE UNIQUE INDEX users_oidc_key ON users (oidc_issuer, oidc_subject) WHERE oidc_subject IS NOT NULL;

-- Personal API tokens (openapi: /tokens). A token acts as the user who made
-- it, with that user's role in each team (read on every request, so a role
-- change applies at once), limited to team_ids when not empty. Only a
-- SHA-256 of the secret is stored.
CREATE TABLE user_tokens (
    id           text PRIMARY KEY CHECK (id ~ '^tok_[0-9a-z]{26}$'),
    user_id      text NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    name         text NOT NULL CHECK (length(name) BETWEEN 1 AND 100),
    prefix       text NOT NULL DEFAULT '',
    hash         bytea NOT NULL UNIQUE,
    team_ids     text[] NOT NULL DEFAULT '{}' CHECK (array_position(team_ids, NULL) IS NULL),
    created_at   timestamptz NOT NULL DEFAULT now(),
    last_used_at timestamptz,
    expires_at   timestamptz
);
CREATE INDEX user_tokens_user ON user_tokens (user_id);

ALTER TABLE outbox ADD COLUMN payload jsonb NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE outbox DROP COLUMN payload;
DROP TABLE user_tokens;
DROP INDEX users_oidc_key;
ALTER TABLE users DROP CONSTRAINT users_oidc_both;
ALTER TABLE users DROP COLUMN oidc_subject;
ALTER TABLE users DROP COLUMN oidc_issuer;
