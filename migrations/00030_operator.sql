-- SPDX-License-Identifier: AGPL-3.0-only
-- ployd-operator (WP-04): status mirrored back from the CRs, release garbage
-- collection, and a NOTIFY so the outbox reconciler wakes on each new row.

-- +goose Up
-- The release the operator last saw serving (Environment status), mirrored
-- from the CR. Updated in the same transaction as the deploy.succeeded event,
-- with a "changed" guard, so the event is written once per pointer swap.
ALTER TABLE environments
    ADD COLUMN deployed_release_id text REFERENCES releases (id) ON DELETE SET NULL,
    ADD COLUMN deployed_at timestamptz;

-- Set when garbage collection removed the Release CR (and, later, its
-- manifest). The row stays for history; a pruned release is never projected
-- into a CR again.
ALTER TABLE releases ADD COLUMN pruned_at timestamptz;
CREATE INDEX releases_gc ON releases (environment_id, id DESC) WHERE pruned_at IS NULL;

-- +goose StatementBegin
CREATE FUNCTION outbox_notify() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_notify('ployd_outbox', NEW.id::text);
    RETURN NULL;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER outbox_notify AFTER INSERT ON outbox
    FOR EACH ROW EXECUTE FUNCTION outbox_notify();

-- +goose Down
DROP TRIGGER outbox_notify ON outbox;
DROP FUNCTION outbox_notify();
DROP INDEX releases_gc;
ALTER TABLE releases DROP COLUMN pruned_at;
ALTER TABLE environments DROP COLUMN deployed_at, DROP COLUMN deployed_release_id;
