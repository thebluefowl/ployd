-- SPDX-License-Identifier: AGPL-3.0-only
-- WP-28: env vars backed by an External Secrets Operator store.
--
-- env_vars.source        value: the sealed value_encrypted is the value;
--                        external: ext_store / ext_key / ext_property name a
--                        remote secret (value_encrypted holds an empty value).

-- +goose Up
ALTER TABLE env_vars
    ADD COLUMN source text NOT NULL DEFAULT 'value' CHECK (source IN ('value', 'external')),
    ADD COLUMN ext_store text,
    ADD COLUMN ext_key text,
    ADD COLUMN ext_property text;

-- +goose Down
ALTER TABLE env_vars
    DROP COLUMN ext_property,
    DROP COLUMN ext_key,
    DROP COLUMN ext_store,
    DROP COLUMN source;
