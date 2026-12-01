ALTER TABLE pending_claim_requests ADD COLUMN accepted_upstream BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE pending_claim_requests ADD COLUMN retry_delay_ms BIGINT NOT NULL DEFAULT 0;
