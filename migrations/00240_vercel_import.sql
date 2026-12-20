-- SPDX-License-Identifier: AGPL-3.0-only
-- WP-26: Vercel import.
--
-- projects.github_write_access  a project admin has opted into letting Ployd
--                               write to the repository through the GitHub
--                               App (the import opens a pull request). Off by
--                               default; the App also needs the Contents and
--                               Pull requests write permissions.

-- +goose Up
ALTER TABLE projects
    ADD COLUMN github_write_access boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE projects
    DROP COLUMN github_write_access;
