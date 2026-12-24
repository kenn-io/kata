CREATE INDEX idx_events_next_claim ON events(project_id, left(payload::jsonb ->> 'idempotency_key', 256), id DESC) WHERE type = 'issue.assigned';
