-- SPDX-License-Identifier: AGPL-3.0-only
-- WP-12: previews, the preview cap and promote.
--
-- environments.from_fork        the preview follows a pull request from a
--                               fork: its pods never get the project's env.
-- environments.last_push_at     the newest push to the preview's PR or
--                               branch; a preview is deleted 14 days after it.
-- environments.queued_at        a wake that the preview cap refused in
--                               queue mode (previewWhenFull = queue); the
--                               oldest is woken when a slot frees up.
-- environments.open_connections open connections the edge last reported
--                               (ReportTraffic); a preview with any is
--                               never put to sleep or evicted.
-- environments.github_deployment_id, github_comment_id
--                               the GitHub Deployment and the one PR
--                               comment Ployd keeps updated in place.
-- environments.head_sha         the commit the preview was last asked to
--                               build (final commit status on close).
-- builds.promoted_from          for a promote rebuild, the preview release
--                               promoted (release.promoted names it).
-- preview_signing_keys          Ed25519 keys signing preview access tokens
--                               and share links (crates/ployd-edge access.rs);
--                               private_key_encrypted is envelope-sealed.

-- +goose Up
ALTER TABLE environments
    ADD COLUMN from_fork            boolean NOT NULL DEFAULT false,
    ADD COLUMN last_push_at         timestamptz,
    ADD COLUMN queued_at            timestamptz,
    ADD COLUMN open_connections     integer NOT NULL DEFAULT 0 CHECK (open_connections >= 0),
    ADD COLUMN github_deployment_id bigint,
    ADD COLUMN github_comment_id    bigint,
    ADD COLUMN head_sha             text;
CREATE INDEX environments_live_previews ON environments (state) WHERE kind = 'preview' AND state <> 'deleted';

ALTER TABLE builds ADD COLUMN promoted_from text REFERENCES releases (id) ON DELETE SET NULL;

CREATE TABLE preview_signing_keys (
    id                    text PRIMARY KEY,
    private_key_encrypted bytea NOT NULL,
    created_at            timestamptz NOT NULL DEFAULT now()
);

-- The GitHub notifier's position in the events table (one row).
CREATE TABLE preview_notifier (
    id       boolean PRIMARY KEY DEFAULT true CHECK (id),
    last_seq bigint NOT NULL DEFAULT 0
);

-- +goose Down
DROP TABLE preview_notifier;
DROP TABLE preview_signing_keys;
ALTER TABLE builds DROP COLUMN promoted_from;
DROP INDEX environments_live_previews;
ALTER TABLE environments
    DROP COLUMN head_sha,
    DROP COLUMN github_comment_id,
    DROP COLUMN github_deployment_id,
    DROP COLUMN open_connections,
    DROP COLUMN queued_at,
    DROP COLUMN last_push_at,
    DROP COLUMN from_fork;
