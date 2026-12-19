-- SPDX-License-Identifier: AGPL-3.0-only
-- WP-21: a SQLite database deployed with the app (Litestream to object
-- storage).
--
-- projects.database                the project's database ('sqlite'), NULL for none.
-- projects.database_seed_previews  new previews start from a copy of the
--                                  production database, not an empty one
--                                  (off by default; project:admin turns it on).
-- environments.db_restore_to       point-in-time restore requested for the
--                                  environment's database;
-- environments.db_restore_applied  the operator has restored to it.
-- environments.db_size_bytes       the database file's last measured size.

-- +goose Up
ALTER TABLE projects
    ADD COLUMN database                text CHECK (database IN ('sqlite')),
    ADD COLUMN database_seed_previews  boolean NOT NULL DEFAULT false;
ALTER TABLE environments
    ADD COLUMN db_restore_to      timestamptz,
    ADD COLUMN db_restore_applied boolean NOT NULL DEFAULT false,
    ADD COLUMN db_size_bytes      bigint;

-- +goose Down
ALTER TABLE environments
    DROP COLUMN db_size_bytes,
    DROP COLUMN db_restore_applied,
    DROP COLUMN db_restore_to;
ALTER TABLE projects
    DROP COLUMN database_seed_previews,
    DROP COLUMN database;
