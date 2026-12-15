CREATE INDEX idx_events_close_idempotency
  ON events(project_id, left(payload::jsonb ->> 'idempotency_key', 256), created_at)
  WHERE type = 'issue.closed' AND (payload::jsonb ->> 'idempotency_key') IS NOT NULL;
ANALYZE events;
