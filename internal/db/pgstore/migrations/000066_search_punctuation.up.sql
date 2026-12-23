CREATE OR REPLACE FUNCTION kata_search_text(value text) RETURNS text LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT translate(value, $punct$!"#$%&'()*+,-./:;<=>?@[\]^_`{|}~$punct$, repeat(' ', 32))
$$;

CREATE OR REPLACE FUNCTION rebuild_issue_search(p_issue_id BIGINT) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
  INSERT INTO issues_search (issue_id, tsv)
    SELECT id, to_tsvector('kata_simple_unaccent', kata_search_text(title || ' ' || coalesce(body, ''))) || strip(to_tsvector('kata_simple_unaccent', title || ' ' || coalesce(body, '')))
    FROM issues WHERE id = p_issue_id
    ON CONFLICT (issue_id) DO UPDATE SET tsv = EXCLUDED.tsv;
END $$;

DROP INDEX IF EXISTS idx_comments_search;
CREATE INDEX idx_comments_search ON comments USING GIN ((to_tsvector('kata_simple_unaccent', kata_search_text(body)) || strip(to_tsvector('kata_simple_unaccent', body))));

UPDATE issues_search s SET tsv = to_tsvector('kata_simple_unaccent', kata_search_text(i.title || ' ' || coalesce(i.body, ''))) || strip(to_tsvector('kata_simple_unaccent', i.title || ' ' || coalesce(i.body, '')))
  FROM issues i WHERE i.id = s.issue_id;
ANALYZE comments;
ANALYZE issues_search;
