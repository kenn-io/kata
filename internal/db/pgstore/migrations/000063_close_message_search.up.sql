-- Keep one entry per position for single-term ranking. A close has no size
-- limit, so split documents that exceed PostgreSQL's 1 MiB tsvector limit.
CREATE FUNCTION close_message_terms(message text) RETURNS text[]
LANGUAGE plpgsql IMMUTABLE STRICT SET search_path FROM CURRENT AS $$
DECLARE
  midpoint integer;
  boundary integer;
BEGIN
  RETURN ARRAY(
    SELECT lexeme FROM unnest(to_tsvector('kata_simple_unaccent', message)) AS term
    CROSS JOIN LATERAL unnest(term.positions)
  );
EXCEPTION WHEN program_limit_exceeded THEN
  midpoint := length(message) / 2;
  IF midpoint = 0 THEN RAISE; END IF;
  -- Prefer a word boundary near the middle. Even a run without spaces
  -- must shrink on each recursive call.
  boundary := regexp_instr(substr(message, midpoint + 1, midpoint / 2), '[[:space:]]');
  RETURN close_message_terms(left(message, midpoint + boundary))
      || close_message_terms(substr(message, midpoint + boundary + 1));
END $$;

CREATE INDEX idx_events_close_message_search ON events
  USING GIN (close_message_terms(payload::jsonb ->> 'message'))
  WHERE type = 'issue.closed' AND jsonb_typeof(payload::jsonb -> 'message') = 'string';
ANALYZE events;
