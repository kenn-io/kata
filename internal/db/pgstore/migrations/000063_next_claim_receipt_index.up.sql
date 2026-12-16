CREATE INDEX idx_events_next_claim_receipt
  ON events(project_id, (payload::jsonb ->> 'project_uid'), left(payload::jsonb ->> 'idempotency_key', 256))
  WHERE type = 'project.next_claim_resolved';
CREATE INDEX idx_events_next_claim_empty
  ON events(project_id, created_at, id)
  WHERE type = 'project.next_claim_resolved' AND payload::jsonb -> 'version' = '1'::jsonb
    AND payload::jsonb -> 'issue_uid' IS NULL AND payload::jsonb -> 'assignment_event_uid' IS NULL;
CREATE INDEX idx_events_author_rewrite
  ON events((payload::jsonb ->> 'project_uid'), left(payload::jsonb ->> 'from', 256), id)
  WHERE type = 'project.author_rewritten';
ANALYZE events;
