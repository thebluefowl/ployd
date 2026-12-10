-- SPDX-License-Identifier: AGPL-3.0-only
-- WP-15 (Next.js and NestJS). ployd-build writes these when a server build
-- succeeds; the operator and the edge control server read them; a
-- rollback or promote copies them.
--
-- static_manifest_key    manifests/<release>.json listing the files
--                        ployd-edge serves for a node-server release
--                        (Next.js _next/static and public/); NULL: none.
-- route_timeout_seconds  the Gateway's upstream timeout: ployd.toml
--                        [server] route_timeout, else the largest
--                        maxDuration the app's routes export; NULL: the
--                        default (60 s).
-- framework              the build plan's framework (nextjs, nestjs,
--                        node, vite, ...).

-- +goose Up
ALTER TABLE releases
    ADD COLUMN static_manifest_key   text CHECK (static_manifest_key ~ '^manifests/[A-Za-z0-9_]+\.json$'),
    ADD COLUMN route_timeout_seconds integer CHECK (route_timeout_seconds BETWEEN 1 AND 86400),
    ADD COLUMN framework             text;

-- +goose Down
ALTER TABLE releases
    DROP COLUMN framework,
    DROP COLUMN route_timeout_seconds,
    DROP COLUMN static_manifest_key;
