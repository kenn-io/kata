-- Index a prefix, since a message over PostgreSQL's 1 MiB tsvector limit would
-- fail the close. Hyphenated words are stored whole and in parts, so 200,000
-- characters can still exceed it.
CREATE INDEX idx_events_close_message_search ON events
  USING GIN (kata_search_vector(left(payload::jsonb ->> 'message', 100000)))
  WHERE type = 'issue.closed' AND jsonb_typeof(payload::jsonb -> 'message') = 'string';
ANALYZE events;
