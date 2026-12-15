CREATE INDEX idx_events_close_message_search ON events
  USING GIN (to_tsvector('kata_simple_unaccent', payload::jsonb ->> 'message'))
  WHERE type = 'issue.closed' AND jsonb_typeof(payload::jsonb -> 'message') = 'string';
ANALYZE events;
