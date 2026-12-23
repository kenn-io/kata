-- Keep large messages out of the GIN expression: a single tsvector is
-- limited to 1 MiB. The second index locates just those events at query time.
CREATE INDEX idx_events_close_message_search ON events
  USING GIN (kata_search_vector(CASE WHEN length(payload::jsonb ->> 'message') <= 100000 THEN payload::jsonb ->> 'message' END))
  WHERE type = 'issue.closed' AND jsonb_typeof(payload::jsonb -> 'message') = 'string'
    AND length(payload::jsonb ->> 'message') <= 100000;
CREATE INDEX idx_events_large_close_message ON events (issue_id)
  WHERE type = 'issue.closed' AND jsonb_typeof(payload::jsonb -> 'message') = 'string'
    AND length(payload::jsonb ->> 'message') > 100000;
ANALYZE events;
