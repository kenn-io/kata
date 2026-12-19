-- Preserve parser boundaries even when a message exceeds the 1 MiB
-- tsvector limit. The fallback reads lexemes from the same configuration
-- one token at a time, folding unaccent's output as simple would.
CREATE FUNCTION close_message_terms(message text) RETURNS text[]
LANGUAGE plpgsql IMMUTABLE STRICT SET search_path FROM CURRENT AS $$
BEGIN
  RETURN tsvector_to_array(to_tsvector('kata_simple_unaccent', message));
EXCEPTION WHEN program_limit_exceeded THEN
  RETURN ARRAY(
    SELECT DISTINCT lower(lexeme)
    FROM ts_debug('kata_simple_unaccent', message) AS parsed
    CROSS JOIN LATERAL unnest(parsed.lexemes) AS lexeme
    WHERE octet_length(parsed.token) < 2048
  );
END $$;

CREATE INDEX idx_events_close_message_search ON events
  USING GIN (close_message_terms(payload::jsonb ->> 'message'))
  WHERE type = 'issue.closed' AND jsonb_typeof(payload::jsonb -> 'message') = 'string';
ANALYZE events;
