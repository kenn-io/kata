CREATE OR REPLACE FUNCTION kata_search_vector(value text) RETURNS tsvector
LANGUAGE plpgsql COST 10000 IMMUTABLE STRICT SET search_path FROM CURRENT AS $$
BEGIN
  RETURN to_tsvector('kata_simple_unaccent', kata_search_text(value)) || strip(to_tsvector('kata_simple_unaccent', value));
EXCEPTION WHEN program_limit_exceeded THEN
  BEGIN
    -- Keep documents that fit before schema 68 searchable by their original words.
    RETURN to_tsvector('kata_simple_unaccent', value);
  EXCEPTION WHEN program_limit_exceeded THEN
    -- Index the separated words at the start. The extra character shows whether
    -- the last word is complete.
    BEGIN
      RETURN to_tsvector('kata_simple_unaccent', kata_search_text(regexp_replace(left(value || ' ', 100001), '[^[:space:][:punct:]]*$', '')));
    EXCEPTION WHEN program_limit_exceeded THEN
      -- Search data must never stop a save.
      RETURN '';
    END;
  END;
END $$;
