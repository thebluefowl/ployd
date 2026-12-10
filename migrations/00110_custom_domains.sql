-- SPDX-License-Identifier: AGPL-3.0-only
-- WP-17: custom domains.
--
-- projects.domain_token   the per-project value every custom domain of the
--                         project must publish in TXT _ployd-challenge.<host>
--                         before it is attached (created with the first
--                         domain; domains.ownership_value copies it).
-- domains.hostname        lowercase only (UNIQUE across the install already:
--                         one project per hostname).
-- domains_check           the DNS checker walks every domain each minute.
--
-- States: verification_state pending_dns -> pending_ownership -> verified
-- (error when a verified domain stops resolving to the gateway or loses its
-- TXT record); tls_state pending -> issued, written by ployd-operator once
-- the certificate is ready and the listener is attached. The API's
-- Domain.state is derived from the two (internal/domains.State).

-- +goose Up
ALTER TABLE projects ADD COLUMN domain_token text;
ALTER TABLE domains ADD CONSTRAINT domains_hostname_lower CHECK (hostname = lower(hostname));
CREATE INDEX domains_check ON domains (last_checked_at NULLS FIRST);
CREATE INDEX domains_environment ON domains (environment_id);

-- +goose Down
DROP INDEX domains_environment;
DROP INDEX domains_check;
ALTER TABLE domains DROP CONSTRAINT domains_hostname_lower;
ALTER TABLE projects DROP COLUMN domain_token;
