-- SPDX-License-Identifier: AGPL-3.0-only
-- WP-05 (ployd-build): what the build scheduler keeps on a build row.
--
-- release_id      the release id generated before the build pod runs (it is
--                 ployd-sync's --release argument; the release row with this
--                 id is inserted only when the build succeeds, so no FK).
-- environment_id  the environment the build deploys to (production for a
--                 push to the production branch), resolved at claim time.
-- approval        fork PR builds start 'required' and run only once someone
--                 with deploy:preview approves ('approved'); every other
--                 build is 'none'.
-- claimed_by      the scheduler replica running it (its log address), and
-- heartbeat_at    when that replica last said it is alive; a running build
--                 whose heartbeat is stale is adopted by another replica.
-- attempts        pods started for it (a lost builder is retried once).
-- pod_name, node_name  the current pod and the node it ran on (a retry
--                 avoids that node).
-- manifest_key    manifests/<release_id>.json once ployd-sync wrote it.

-- +goose Up
ALTER TABLE builds
    ADD COLUMN release_id     text CHECK (release_id ~ '^rel_[0-9a-z]{26}$'),
    ADD COLUMN environment_id text REFERENCES environments (id) ON DELETE SET NULL,
    ADD COLUMN approval       text NOT NULL DEFAULT 'none' CHECK (approval IN ('none', 'required', 'approved')),
    ADD COLUMN approved_by    text,
    ADD COLUMN approved_at    timestamptz,
    ADD COLUMN claimed_by     text,
    ADD COLUMN heartbeat_at   timestamptz,
    ADD COLUMN attempts       integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    ADD COLUMN pod_name       text,
    ADD COLUMN node_name      text,
    ADD COLUMN manifest_key   text;
CREATE UNIQUE INDEX builds_release_id ON builds (release_id) WHERE release_id IS NOT NULL;
-- The queue: claim order is priority, then age.
CREATE INDEX builds_queued ON builds (created_at, id) WHERE status = 'queued';
-- Superseding looks for newer builds of the same branch.
CREATE INDEX builds_branch ON builds (project_id, branch, id DESC);

-- +goose Down
DROP INDEX builds_branch;
DROP INDEX builds_queued;
DROP INDEX builds_release_id;
ALTER TABLE builds
    DROP COLUMN manifest_key,
    DROP COLUMN node_name,
    DROP COLUMN pod_name,
    DROP COLUMN attempts,
    DROP COLUMN heartbeat_at,
    DROP COLUMN claimed_by,
    DROP COLUMN approved_at,
    DROP COLUMN approved_by,
    DROP COLUMN approval,
    DROP COLUMN environment_id,
    DROP COLUMN release_id;
