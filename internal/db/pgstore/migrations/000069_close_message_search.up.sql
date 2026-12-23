-- Account for parsing and normalizing each document even on small event logs.
ALTER FUNCTION kata_search_vector(text) COST 10000;

-- Pad complete messages so trimming the cut word preserves the last whole word.
CREATE INDEX idx_events_close_message_search ON events
  USING GIN (kata_search_vector(regexp_replace(left((payload::jsonb ->> 'message') || ' ', 100001), '[^[:space:][:punct:]]*$', '')))
  WHERE type = 'issue.closed' AND jsonb_typeof(payload::jsonb -> 'message') = 'string';
ANALYZE events;
