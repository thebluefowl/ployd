-- SPDX-License-Identifier: AGPL-3.0-only
-- WP-13 (server images): what a node-server release runs. The builder
-- writes these when a server build succeeds; the operator's node-server
-- driver (WP-13 part b) reads them. A rollback or promote copies them.
--
-- image_ref    the full image reference by digest,
--              <registry>/<team>/<project>@sha256:<64 hex>; NULL for SPAs.
-- port         the port the app listens on (PORT is set to it).
-- health_path  the readiness path; NULL means a TCP check.
--
-- builds.image_digest (00002) holds the pushed digest, sha256:<64 hex>.

-- +goose Up
ALTER TABLE releases
    ADD COLUMN image_ref   text CHECK (image_ref ~ '@sha256:[0-9a-f]{64}$'),
    ADD COLUMN port        integer NOT NULL DEFAULT 3000 CHECK (port BETWEEN 1 AND 65535),
    ADD COLUMN health_path text CHECK (health_path ~ '^/');

-- +goose Down
ALTER TABLE releases
    DROP COLUMN health_path,
    DROP COLUMN port,
    DROP COLUMN image_ref;
