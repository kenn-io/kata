-- Fold stored search text in Go's way, so both backends match the same words.
-- kata_fold mirrors textmatch.Fold, which SQLite calls directly: stored and
-- typed text compare equal when they differ only in ignored ways.
CREATE OR REPLACE FUNCTION kata_fold(value text) RETURNS text
LANGUAGE plpgsql IMMUTABLE STRICT PARALLEL SAFE AS $$
DECLARE
  folded text;
BEGIN
  -- ASCII text needs only lowercasing.
  IF octet_length(value) = char_length(value) THEN
    RETURN lower(value COLLATE "C");
  END IF;
  -- Drop the marks after Latin and Greek letters, and the dots of U+0451.
  folded := regexp_replace(normalize(value, NFD),
    '([A-Za-z\u00aa\u00ba\u00c0-\u00d6\u00d8-\u00f6\u00f8-\u02af\u0370-\u0373\u0376\u0377\u037a-\u037d\u037f\u0386\u0388-\u03ff\u1d00-\u1dbf\u1e00-\u1fbc\u1fbe\u1fc2-\u1fcc\u1fd0-\u1fdb\u1fe0-\u1fec\u1ff2-\u1ffc\u2c60-\u2c7f\ua720-\ua7ff\uab30-\uab6f\uff21-\uff3a\uff41-\uff5a])[\u0300-\u036f\u1ab0-\u1aff\u1dc0-\u1dff\u20d0-\u20dc\u20e1\u20e5-\u20f0\ufe00-\ufe0f\ufe20-\ufe2f\u0483-\u0487\ua66f\ua674-\ua67d\ua69e\ua69f\ua6f0\ua6f1]+',
    '\1', 'g');
  folded := normalize(regexp_replace(folded,
    '([\u0415\u0435][\u0300-\u0307\u0309-\u036f\u1ab0-\u1aff\u1dc0-\u1dff\u20d0-\u20dc\u20e1\u20e5-\u20f0\ufe00-\ufe0f\ufe20-\ufe2f\u0483-\u0487\ua66f\ua674-\ua67d\ua69e\ua69f\ua6f0\ua6f1]*)\u0308+',
    '\1', 'g'), NFC);
  folded := translate(folded,
    'ＡＢＣＤＥＦＧＨＩＪＫＬＭＮＯＰＱＲＳＴＵＶＷＸＹＺａｂｃｄｅｆｇｈｉｊｋｌｍｎｏｐｑｒｓｔｕｖｗｘｙｚ０１２３４５６７８９',
    'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789');
  folded := translate(lower(folded COLLATE pg_catalog.pg_c_utf8), 'øđłςſµϐϑϕϖϰϱϵᲀᲁᲂᲃᲄᲅᲆᲇᲈ', 'odlσsμβθφπκρεвдосттъѣꙋ');
  folded := replace(replace(replace(folded, 'և', 'եւ'), 'ﬓ', 'մն'), 'ﬔ', 'մե');
  folded := replace(replace(replace(folded, 'ﬕ', 'մի'), 'ﬖ', 'վն'), 'ﬗ', 'մխ');
  folded := replace(replace(replace(folded, 'ß', 'ss'), 'ﬀ', 'ff'), 'ﬁ', 'fi');
  folded := replace(replace(replace(folded, 'ﬂ', 'fl'), 'ﬃ', 'ffi'), 'ﬄ', 'ffl');
  RETURN replace(replace(replace(folded, 'ﬅ', 'st'), 'ﬆ', 'st'), 'ŉ', 'ʼn');
END $$;

ALTER TEXT SEARCH CONFIGURATION kata_simple_unaccent
  ALTER MAPPING FOR hword, hword_part, word
  WITH pg_catalog.simple;

CREATE OR REPLACE FUNCTION kata_search_vector(value text) RETURNS tsvector
LANGUAGE plpgsql COST 10000 IMMUTABLE STRICT SET search_path FROM CURRENT AS $$
DECLARE
  folded text := kata_fold(value);
BEGIN
  RETURN to_tsvector('kata_simple_unaccent', kata_search_text(folded)) || strip(to_tsvector('kata_simple_unaccent', folded));
EXCEPTION WHEN program_limit_exceeded THEN
  -- Keep documents that fit before schema 68 searchable by their original words.
  RETURN to_tsvector('kata_simple_unaccent', folded);
END $$;

-- The index holds vectors of unfolded text.
DROP INDEX idx_events_close_message_search;

ALTER TABLE issues_search ADD COLUMN title_fold TEXT, ADD COLUMN body_fold TEXT;
UPDATE issues_search s SET tsv = kata_search_vector(i.title || ' ' || coalesce(i.body, '')),
    title_fold = kata_fold(i.title), body_fold = kata_fold(coalesce(i.body, ''))
  FROM issues i WHERE i.id = s.issue_id;
ALTER TABLE issues_search ALTER COLUMN title_fold SET NOT NULL, ALTER COLUMN body_fold SET NOT NULL;

CREATE OR REPLACE FUNCTION rebuild_issue_search(p_issue_id BIGINT) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
  INSERT INTO issues_search (issue_id, tsv, title_fold, body_fold)
    SELECT id, kata_search_vector(title || ' ' || coalesce(body, '')), kata_fold(title), kata_fold(coalesce(body, ''))
    FROM issues WHERE id = p_issue_id
    ON CONFLICT (issue_id) DO UPDATE
      SET tsv = EXCLUDED.tsv, title_fold = EXCLUDED.title_fold, body_fold = EXCLUDED.body_fold;
END $$;

-- One statement, so the table is rewritten once.
ALTER TABLE comments
  ADD COLUMN body_fold TEXT GENERATED ALWAYS AS (kata_fold(body)) STORED,
  ALTER COLUMN tsv SET EXPRESSION AS (kata_search_vector(body));

CREATE INDEX idx_events_close_message_search ON events
  USING GIN (kata_search_vector(regexp_replace(left((payload::jsonb ->> 'message') || ' ', 100001), '[^[:space:][:punct:]]*$', '')))
  WHERE type = 'issue.closed' AND jsonb_typeof(payload::jsonb -> 'message') = 'string';
ANALYZE comments;
ANALYZE issues_search;
ANALYZE events;
