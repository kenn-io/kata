CREATE INDEX idx_events_next_claim_receipt
  ON events(project_id, left(payload::jsonb ->> 'idempotency_key', 256))
  WHERE type = 'project.next_claim_resolved';
ANALYZE events;
