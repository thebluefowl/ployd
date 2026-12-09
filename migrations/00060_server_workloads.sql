-- SPDX-License-Identifier: AGPL-3.0-only
-- WP-13 part b (ployd-operator runs node-server releases).
--
-- releases.image_ref / port / health_path are written by ployd-build (WP-13
-- part a, its own migration in 00050-00059 adds them); IF NOT EXISTS keeps
-- this migration correct whichever lands first. The operator reads them.
--
-- environments.asleep          desired state of a server-app preview: true
--                              scales it to zero. Set by the preview idle
--                              timer (WP-12), cleared by ployd-api when the
--                              edge asks to Wake it.
-- environments.woken_at        when the last Wake was asked (preview.woken
--                              reports the wait).
-- environments.failed_release_id the release whose rollout last failed; the
--                              deploy.failed event is written once per release.

-- +goose Up
ALTER TABLE releases
    ADD COLUMN IF NOT EXISTS image_ref   text,
    ADD COLUMN IF NOT EXISTS port        integer,
    ADD COLUMN IF NOT EXISTS health_path text;

ALTER TABLE environments
    ADD COLUMN asleep            boolean NOT NULL DEFAULT false,
    ADD COLUMN woken_at          timestamptz,
    ADD COLUMN failed_release_id text REFERENCES releases (id) ON DELETE SET NULL;

-- +goose Down
ALTER TABLE environments
    DROP COLUMN failed_release_id,
    DROP COLUMN woken_at,
    DROP COLUMN asleep;
-- releases.image_ref, port and health_path belong to WP-13 part a's
-- migration when it is present; dropping them here would break it.
