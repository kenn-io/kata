CREATE INDEX idx_events_assignment_idempotency
  ON events(project_id, left(payload::jsonb ->> 'idempotency_key', 256), created_at)
  WHERE type = 'issue.assigned' AND (payload::jsonb ->> 'idempotency_key') IS NOT NULL;
ANALYZE events;
