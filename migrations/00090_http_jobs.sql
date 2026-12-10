-- SPDX-License-Identifier: AGPL-3.0-only
-- WP-19a: HTTP jobs scheduled by ployd-api (internal/jobs, River).
--
-- job_runs.duration_ms        how long the request took (all attempts).
-- job_runs.response_excerpt   the first 4 KiB of the last response body.
-- job_runs.error              why a run failed without a response (timeout,
--                             connection refused, no production release).
-- job_runs.attempts           requests sent (1 + retries used).
-- job_runs_started            retention deletes by started_at.
--
-- Every change to jobs is announced with NOTIFY ployd_jobs so each
-- ployd-api replica rebuilds its River periodic jobs at once (they also
-- poll). River's own tables are created by rivermigrate at ployd-api start.

-- +goose Up
ALTER TABLE job_runs
    ADD COLUMN duration_ms      bigint,
    ADD COLUMN response_excerpt text,
    ADD COLUMN error            text,
    ADD COLUMN attempts         integer NOT NULL DEFAULT 0;
CREATE INDEX job_runs_started ON job_runs (started_at);

-- +goose StatementBegin
CREATE FUNCTION jobs_notify() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_notify('ployd_jobs', '');
    RETURN NULL;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER jobs_notify AFTER INSERT OR UPDATE OR DELETE ON jobs
    FOR EACH STATEMENT EXECUTE FUNCTION jobs_notify();

-- +goose Down
DROP TRIGGER jobs_notify ON jobs;
DROP FUNCTION jobs_notify();
DROP INDEX job_runs_started;
ALTER TABLE job_runs
    DROP COLUMN attempts,
    DROP COLUMN error,
    DROP COLUMN response_excerpt,
    DROP COLUMN duration_ms;
