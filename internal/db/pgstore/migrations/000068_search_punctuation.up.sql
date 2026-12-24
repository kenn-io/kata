CREATE OR REPLACE FUNCTION kata_search_text(value text) RETURNS text LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT translate(value, $punct$!"#$%&'()*+,-./:;<=>?@[\]^_`{|}~$punct$, repeat(' ', 32))
$$;

CREATE OR REPLACE FUNCTION kata_search_vector(value text) RETURNS tsvector
LANGUAGE plpgsql IMMUTABLE STRICT SET search_path FROM CURRENT AS $$
BEGIN
  RETURN to_tsvector('kata_simple_unaccent', kata_search_text(value)) || strip(to_tsvector('kata_simple_unaccent', value));
EXCEPTION WHEN program_limit_exceeded THEN
  -- Keep documents that fit before schema 68 searchable by their original words.
  RETURN to_tsvector('kata_simple_unaccent', value);
END $$;

CREATE OR REPLACE FUNCTION rebuild_issue_search(p_issue_id BIGINT) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
  INSERT INTO issues_search (issue_id, tsv)
    SELECT id, kata_search_vector(title || ' ' || coalesce(body, ''))
    FROM issues WHERE id = p_issue_id
    ON CONFLICT (issue_id) DO UPDATE SET tsv = EXCLUDED.tsv;
END $$;

DROP INDEX IF EXISTS idx_comments_search;
ALTER TABLE comments ADD COLUMN tsv tsvector GENERATED ALWAYS AS (kata_search_vector(body)) STORED;
CREATE INDEX idx_comments_search ON comments USING GIN (tsv);

UPDATE issues_search s SET tsv = kata_search_vector(i.title || ' ' || coalesce(i.body, ''))
  FROM issues i WHERE i.id = s.issue_id;
ANALYZE comments;
ANALYZE issues_search;
