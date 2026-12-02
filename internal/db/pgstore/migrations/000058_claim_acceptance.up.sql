ALTER TABLE pending_claim_requests ADD COLUMN accepted_upstream BOOLEAN NOT NULL DEFAULT FALSE;
UPDATE pending_claim_requests SET accepted_upstream = TRUE WHERE last_error LIKE 'claim request remains pending upstream%';
