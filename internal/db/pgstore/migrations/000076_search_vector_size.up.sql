CREATE OR REPLACE FUNCTION kata_search_vector(value text) RETURNS tsvector
LANGUAGE plpgsql COST 10000 IMMUTABLE STRICT SET search_path FROM CURRENT AS $$
BEGIN
  RETURN to_tsvector('kata_simple_unaccent', kata_search_text(value)) || strip(to_tsvector('kata_simple_unaccent', value));
EXCEPTION WHEN program_limit_exceeded THEN
  BEGIN
    -- Keep documents that fit before schema 68 searchable by their original words.
    RETURN to_tsvector('kata_simple_unaccent', value);
  EXCEPTION WHEN program_limit_exceeded THEN
    -- Index only the whole words at the start. 100,000 characters always fit: a
    -- character takes at most 5 bytes once unaccented, and a hyphenated word is
    -- stored whole and in parts, so the result stays below 1 MiB.
    value := regexp_replace(left(value, 100000), '[^[:space:][:punct:]]*$', '');
    RETURN to_tsvector('kata_simple_unaccent', kata_search_text(value)) || strip(to_tsvector('kata_simple_unaccent', value));
  END;
END $$;
