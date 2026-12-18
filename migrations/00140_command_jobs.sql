-- SPDX-License-Identifier: AGPL-3.0-only
-- WP-19b: command jobs, run by ployd-operator as Kubernetes Jobs (from a
-- CronJob on schedule, or one Job per "run now") on the production
-- release's image.
--
-- job_runs.kube_job_uid   the UID of the Kubernetes Job that is the run, so
--                         the operator records each scheduled Job once.
-- job_runs.log_key        where the run's whole output is stored
--                         (logs/job-<run-id>.txt in object storage).
-- job_runs.log_tail       the end of the output (8 KiB), runtime env values
--                         masked.
--
-- A "run now" of a command job is the outbox kind "job_run" (object: the
-- run ID): ployd-api inserts the running row, the operator starts its Job.

-- +goose Up
ALTER TABLE job_runs
    ADD COLUMN kube_job_uid text UNIQUE,
    ADD COLUMN log_key      text,
    ADD COLUMN log_tail     text;

-- +goose Down
ALTER TABLE job_runs
    DROP COLUMN log_tail,
    DROP COLUMN log_key,
    DROP COLUMN kube_job_uid;
