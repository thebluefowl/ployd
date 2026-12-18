-- SPDX-License-Identifier: AGPL-3.0-only
-- WP-23: external databases.
--
-- db_connections.token_encrypted     the token of a REST-style connection
--                                    (engine redis_rest), sealed like
--                                    url_encrypted; NULL for the others.
-- db_connections.check_requested_at  set by ployd-api when a reachability
--                                    test is wanted (on save and on "test");
--                                    ployd-operator runs it from a pod in the
--                                    team namespace, records last_check_* and
--                                    clears it, unless a newer request came.
-- project_db_links                   one row per (project, variable, scope):
--                                    the 00003 shape (one row per variable
--                                    with a scopes array) could not say who
--                                    may change a link, since secrets:<env>
--                                    depends on the scope. It was never
--                                    written before this package, so it is
--                                    recreated rather than migrated.

-- +goose Up
ALTER TABLE db_connections
    ADD COLUMN token_encrypted bytea,
    ADD COLUMN check_requested_at timestamptz,
    ADD COLUMN created_by text,
    ADD CONSTRAINT db_connections_engine
        CHECK (engine IN ('postgres', 'mysql', 'mongodb', 'redis', 'redis_rest', 'url')),
    ADD CONSTRAINT db_connections_tls_mode CHECK (tls_mode IN ('disable', 'require', 'verify-full')),
    ADD CONSTRAINT db_connections_name CHECK (name ~ '^[a-z0-9]([a-z0-9-]{0,50}[a-z0-9])?$');
CREATE INDEX db_connections_check ON db_connections (check_requested_at) WHERE check_requested_at IS NOT NULL;

DROP TABLE project_db_links;
CREATE TABLE project_db_links (
    id               text PRIMARY KEY CHECK (id ~ '^dbl_[0-9a-z]{26}$'),
    project_id       text NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    db_connection_id text NOT NULL REFERENCES db_connections (id) ON DELETE CASCADE,
    env_var_name     text NOT NULL CHECK (env_var_name ~ '^[A-Za-z_][A-Za-z0-9_]*$'),
    scope            text NOT NULL CHECK (scope ~ '^(production|preview|branch:.+)$'),
    created_by       text,
    created_at       timestamptz NOT NULL DEFAULT now(),
    UNIQUE (project_id, env_var_name, scope)
);
CREATE INDEX project_db_links_connection ON project_db_links (db_connection_id);

-- +goose Down
DROP TABLE project_db_links;
CREATE TABLE project_db_links (
    project_id       text NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    db_connection_id text NOT NULL REFERENCES db_connections (id) ON DELETE CASCADE,
    env_var_name     text NOT NULL CHECK (env_var_name ~ '^[A-Za-z_][A-Za-z0-9_]*$'),
    scopes           text[] NOT NULL DEFAULT '{}',
    created_at       timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (project_id, db_connection_id, env_var_name)
);
DROP INDEX db_connections_check;
ALTER TABLE db_connections
    DROP CONSTRAINT db_connections_name,
    DROP CONSTRAINT db_connections_tls_mode,
    DROP CONSTRAINT db_connections_engine,
    DROP COLUMN created_by,
    DROP COLUMN check_requested_at,
    DROP COLUMN token_encrypted;
