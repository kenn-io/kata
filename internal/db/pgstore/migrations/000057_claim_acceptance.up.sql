ALTER TABLE pending_claim_requests ADD COLUMN accepted_upstream BOOLEAN NOT NULL DEFAULT FALSE;
UPDATE pending_claim_requests SET accepted_upstream = TRUE WHERE last_attempt_at IS NOT NULL AND rejected_at IS NULL AND resolved_at IS NULL;
