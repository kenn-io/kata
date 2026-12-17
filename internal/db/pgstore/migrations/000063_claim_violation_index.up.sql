CREATE INDEX idx_events_claim_violated ON events(project_id, id) WHERE type = 'claim.violated';
ANALYZE events;
