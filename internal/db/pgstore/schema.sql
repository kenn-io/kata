-- Canonical kata Postgres schema at db.CurrentSchemaVersion(). Semantically
-- equivalent to internal/db/sqlitestore/schema.sql, with the SQLite-specific
-- constructs translated to Postgres below.
--
-- Translation conventions:
--   INTEGER PRIMARY KEY AUTOINCREMENT  -> BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY
--   INTEGER NOT NULL (FK)              -> BIGINT NOT NULL
--   DATETIME default strftime          -> TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', ...)
--   DATETIME nullable                  -> TEXT nullable
--   json_valid(x) AND json_type(x)='X' -> jsonb_typeof((x)::jsonb) = 'X'
--   json_valid(x)                      -> (x)::jsonb IS NOT NULL
--   x NOT GLOB '*pat*'                 -> x NOT LIKE '%pat%'
--   x NOT GLOB '*[^...]*'              -> x !~ '[^...]'                     (POSIX regex)
--   json_extract(p, '$.k')             -> (p::jsonb ->> 'k')
--   FTS5 tables + triggers            -> issue search table + 2 triggers, comment and close message expression indexes
--   SQLite RAISE(ABORT, msg) trigger   -> PL/pgSQL function + trigger
--
-- Table order is FK-dependency: parents before children. recurrences appears
-- before issues because issues references recurrences.

CREATE EXTENSION IF NOT EXISTS unaccent WITH SCHEMA public;
DO $$
DECLARE
  extension_schema TEXT;
BEGIN
  SELECT n.nspname
    INTO extension_schema
    FROM pg_extension e
    JOIN pg_namespace n ON n.oid = e.extnamespace
   WHERE e.extname = 'unaccent';
  IF extension_schema <> 'public' THEN
    RAISE EXCEPTION
      'postgres extension "unaccent" is installed in schema "%"; move it to "public" before installing kata',
      extension_schema;
  END IF;
END
$$;

-- Custom text-search config: unaccent over simple. Same lower-no-stem
-- tokenization as SQLite's `unicode61 remove_diacritics 2`.
DROP TEXT SEARCH CONFIGURATION IF EXISTS kata_simple_unaccent;
CREATE TEXT SEARCH CONFIGURATION kata_simple_unaccent (COPY = simple);
ALTER TEXT SEARCH CONFIGURATION kata_simple_unaccent
  ALTER MAPPING FOR hword, hword_part, word
  WITH public.unaccent, pg_catalog.simple;

-- ----------------------------------------------------------------------
-- meta: schema_version / instance_uid / created_by_version (key/value).
-- ----------------------------------------------------------------------
CREATE TABLE meta (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
INSERT INTO meta(key, value) VALUES ('created_by_version', '0.1.0');

-- ----------------------------------------------------------------------
-- projects: top-level project table referenced by everything else.
-- ----------------------------------------------------------------------
CREATE TABLE projects (
  id         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  uid        TEXT NOT NULL UNIQUE,
  name       TEXT NOT NULL UNIQUE,
  created_at TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
  deleted_at TEXT,
  metadata   TEXT NOT NULL DEFAULT '{}'
               CHECK (jsonb_typeof((metadata)::jsonb) = 'object'),
  revision   BIGINT NOT NULL DEFAULT 1,
  CHECK (length(uid) = 26),
  CHECK (length(trim(name)) > 0),
  CHECK (name NOT LIKE '%#%')
);
CREATE INDEX idx_projects_active ON projects(id) WHERE deleted_at IS NULL;

CREATE TABLE project_aliases (
  id              BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  project_id      BIGINT NOT NULL REFERENCES projects(id),
  alias_identity  TEXT UNIQUE NOT NULL,
  alias_kind      TEXT NOT NULL CHECK(alias_kind IN ('git','local')),
  created_at      TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
  CHECK (length(trim(alias_identity)) > 0)
);
CREATE INDEX idx_project_aliases_project ON project_aliases(project_id);

-- recurrences before issues: issues.recurrence_id references recurrences(id).
CREATE TABLE recurrences (
  id                     BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  uid                    TEXT NOT NULL UNIQUE CHECK (length(uid) = 26),
  project_id             BIGINT NOT NULL
                           REFERENCES projects(id) ON DELETE CASCADE,
  rrule                  TEXT NOT NULL,
  dtstart                TEXT NOT NULL,
  timezone               TEXT NOT NULL,
  template_title         TEXT NOT NULL,
  template_body          TEXT NOT NULL DEFAULT '',
  template_owner         TEXT,
  template_priority      INTEGER CHECK (template_priority IS NULL
                            OR template_priority BETWEEN 0 AND 4),
  template_labels        TEXT NOT NULL DEFAULT '[]'
                           CHECK (jsonb_typeof((template_labels)::jsonb) = 'array'),
  template_metadata      TEXT NOT NULL DEFAULT '{}'
                           CHECK (jsonb_typeof((template_metadata)::jsonb) = 'object'),
  next_occurrence_key    TEXT,
  last_materialized_uid  TEXT,
  author                 TEXT NOT NULL CHECK (length(trim(author)) > 0),
  revision               BIGINT NOT NULL DEFAULT 1,
  created_at             TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
  updated_at             TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
  deleted_at             TEXT
);
CREATE INDEX recurrences_project ON recurrences(project_id)
  WHERE deleted_at IS NULL;

CREATE TABLE issues (
  id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  uid           TEXT NOT NULL UNIQUE,
  project_id    BIGINT NOT NULL REFERENCES projects(id),
  short_id      TEXT NOT NULL,
  title         TEXT NOT NULL,
  body          TEXT NOT NULL DEFAULT '',
  status        TEXT NOT NULL CHECK(status IN ('open','closed')) DEFAULT 'open',
  closed_reason TEXT CHECK(closed_reason IN ('done','wontfix','duplicate','superseded','audit-no-change')),
  owner         TEXT,
  assignment_expires_on TEXT,
  priority      INTEGER,
  author        TEXT NOT NULL,
  created_at    TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
  updated_at    TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
  closed_at     TEXT,
  deleted_at    TEXT,
  metadata      TEXT NOT NULL DEFAULT '{}'
                  CHECK (jsonb_typeof((metadata)::jsonb) = 'object'),
  revision      BIGINT NOT NULL DEFAULT 1,
  content_revision BIGINT NOT NULL DEFAULT 0,
  recurrence_id   BIGINT REFERENCES recurrences(id) ON DELETE SET NULL,
  occurrence_key  TEXT,
  CHECK (length(uid) = 26),
  CHECK (length(trim(title))  > 0),
  CHECK (length(trim(author)) > 0),
  CHECK (status = 'closed' OR (closed_at IS NULL AND closed_reason IS NULL)),
  CHECK (priority IS NULL OR priority BETWEEN 0 AND 4),
  CONSTRAINT issues_assignment_expiry_requires_owner
    CHECK (assignment_expires_on IS NULL OR owner IS NOT NULL),
  CHECK (length(short_id) BETWEEN 4 AND 26),
  CHECK (short_id !~ '[^0-9abcdefghjkmnpqrstvwxyz]'),
  CHECK (short_id = lower(substr(uid, 27 - length(short_id), length(short_id))))
);
CREATE INDEX idx_issues_uid_prefix ON issues(uid text_pattern_ops);
CREATE INDEX idx_issues_project_uid_prefix ON issues(project_id, uid text_pattern_ops);
CREATE INDEX idx_issues_project_status_updated
  ON issues(project_id, status, updated_at DESC) WHERE deleted_at IS NULL;
CREATE INDEX idx_issues_project_updated
  ON issues(project_id, updated_at DESC) WHERE deleted_at IS NULL;
CREATE INDEX idx_issues_project_created
  ON issues(project_id, created_at, id) WHERE deleted_at IS NULL;
CREATE INDEX idx_issues_created
  ON issues(created_at, id) WHERE deleted_at IS NULL;
CREATE INDEX idx_issues_metadata ON issues USING GIN ((metadata::jsonb));
CREATE INDEX idx_issues_project_ready_priority
  ON issues(project_id, COALESCE(priority, 5), updated_at DESC, id DESC)
  WHERE status = 'open' AND deleted_at IS NULL;
CREATE INDEX idx_issues_ready_priority
  ON issues(COALESCE(priority, 5), updated_at DESC, id DESC)
  WHERE status = 'open' AND deleted_at IS NULL;
CREATE INDEX idx_issues_ready_updated
  ON issues(updated_at DESC, id DESC)
  WHERE status = 'open' AND deleted_at IS NULL;
CREATE INDEX idx_issues_owner
  ON issues(owner) WHERE owner IS NOT NULL AND deleted_at IS NULL;
CREATE INDEX idx_issues_assignment_expires_on
  ON issues(assignment_expires_on, id) WHERE assignment_expires_on IS NOT NULL;
CREATE UNIQUE INDEX uniq_issues_project_short_id
  ON issues(project_id, short_id);
CREATE UNIQUE INDEX issues_recurrence_occurrence_uniq
  ON issues(recurrence_id, occurrence_key)
  WHERE recurrence_id IS NOT NULL AND occurrence_key IS NOT NULL;

CREATE TABLE comments (
  id         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  uid        TEXT NOT NULL UNIQUE,
  issue_id   BIGINT NOT NULL REFERENCES issues(id),
  author     TEXT NOT NULL,
  body       TEXT NOT NULL,
  created_at TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
  teammate TEXT,
  reply_to_uid TEXT,
  reply_kind TEXT,
  edited_at TEXT,
  CHECK (length(uid) = 26),
  CHECK (length(trim(author)) > 0),
  CHECK (length(trim(body))   > 0)
);
CREATE INDEX idx_comments_issue ON comments(issue_id, created_at);

CREATE INDEX idx_comments_reply_to ON comments(reply_to_uid) WHERE reply_to_uid IS NOT NULL;
CREATE INDEX idx_comments_uid_handle ON comments((lower(substr(uid, 21))));

CREATE TABLE links (
  id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  from_issue_id BIGINT NOT NULL REFERENCES issues(id),
  to_issue_id   BIGINT NOT NULL REFERENCES issues(id),
  from_issue_uid TEXT NOT NULL,
  to_issue_uid   TEXT NOT NULL,
  type          TEXT NOT NULL,
  author        TEXT NOT NULL,
  created_at    TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
  CONSTRAINT links_unique_edge UNIQUE(from_issue_id, to_issue_id, type),
  CONSTRAINT links_type_check CHECK(type IN ('parent','blocks','related')),
  CONSTRAINT links_not_self_check CHECK (from_issue_id <> to_issue_id),
  CONSTRAINT links_from_uid_length_check CHECK (length(from_issue_uid) = 26),
  CONSTRAINT links_to_uid_length_check CHECK (length(to_issue_uid) = 26),
  CONSTRAINT links_author_check CHECK (length(trim(author)) > 0),
  CONSTRAINT links_related_order_check CHECK (type <> 'related' OR from_issue_id < to_issue_id)
);
CREATE UNIQUE INDEX uniq_one_parent_per_child
  ON links(from_issue_id) WHERE type = 'parent';
CREATE INDEX idx_links_from    ON links(from_issue_id, type);
CREATE INDEX idx_links_to      ON links(to_issue_id, type);
CREATE INDEX idx_links_from_uid ON links(from_issue_uid);
CREATE INDEX idx_links_to_uid   ON links(to_issue_uid);

-- ----------------------------------------------------------------------
-- Trigger functions: PG ports of the four SQLite RAISE(ABORT, ...) triggers.
-- ----------------------------------------------------------------------

-- enforce_links_uid_consistency: stored UIDs must match the referenced rows.
CREATE OR REPLACE FUNCTION enforce_links_uid_consistency() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
  from_uid TEXT;
  to_uid TEXT;
BEGIN
  SELECT uid INTO from_uid FROM issues WHERE id = NEW.from_issue_id;
  SELECT uid INTO to_uid   FROM issues WHERE id = NEW.to_issue_id;
  IF NEW.from_issue_uid IS DISTINCT FROM from_uid THEN
    RAISE EXCEPTION 'from_issue_uid does not match from_issue_id';
  END IF;
  IF NEW.to_issue_uid IS DISTINCT FROM to_uid THEN
    RAISE EXCEPTION 'to_issue_uid does not match to_issue_id';
  END IF;
  RETURN NEW;
END $$;

CREATE TRIGGER trg_links_uid_consistency_insert
  BEFORE INSERT ON links
  FOR EACH ROW EXECUTE FUNCTION enforce_links_uid_consistency();
CREATE TRIGGER trg_links_uid_consistency_update
  BEFORE UPDATE ON links
  FOR EACH ROW EXECUTE FUNCTION enforce_links_uid_consistency();

-- enforce_uid_immutable: projects.uid and issues.uid are write-once.
CREATE OR REPLACE FUNCTION enforce_uid_immutable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.uid IS DISTINCT FROM OLD.uid THEN
    RAISE EXCEPTION '%.uid is immutable', TG_TABLE_NAME;
  END IF;
  RETURN NEW;
END $$;

CREATE TRIGGER trg_projects_uid_immutable
  BEFORE UPDATE OF uid ON projects
  FOR EACH ROW EXECUTE FUNCTION enforce_uid_immutable();
CREATE TRIGGER trg_issues_uid_immutable
  BEFORE UPDATE OF uid ON issues
  FOR EACH ROW EXECUTE FUNCTION enforce_uid_immutable();

-- Existing-project federation adoption is the sole operation that may replace
-- a project UID. Keep the runtime role unable to alter tables directly while
-- exposing only this schema-owner operation. SET search_path FROM CURRENT
-- captures the trusted schema, pg_catalog, pg_temp order pinned by bootstrap.
-- Qualify operators explicitly: PostgreSQL resolves operators through the
-- search path independently of relation names, and this function executes as
-- the schema owner.
CREATE OR REPLACE FUNCTION rewrite_project_uid_for_adoption(
  p_project_id BIGINT,
  p_project_uid TEXT
) RETURNS void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path FROM CURRENT
AS $$
BEGIN
  IF EXISTS (
    SELECT 1 FROM federation_bindings
    WHERE project_id OPERATOR(pg_catalog.=) p_project_id
  ) THEN
    RAISE EXCEPTION 'project already has a federation binding';
  END IF;
  IF NOT EXISTS (
    SELECT 1 FROM projects
    WHERE id OPERATOR(pg_catalog.=) p_project_id AND deleted_at IS NULL
  ) THEN
    RAISE EXCEPTION 'active project not found';
  END IF;

  ALTER TABLE projects DISABLE TRIGGER trg_projects_uid_immutable;
  BEGIN
    UPDATE projects SET uid = p_project_uid
    WHERE id OPERATOR(pg_catalog.=) p_project_id;
    IF NOT FOUND THEN
      RAISE EXCEPTION 'project not found';
    END IF;
  EXCEPTION WHEN OTHERS THEN
    ALTER TABLE projects ENABLE TRIGGER trg_projects_uid_immutable;
    RAISE;
  END;
  ALTER TABLE projects ENABLE TRIGGER trg_projects_uid_immutable;
END $$;
REVOKE ALL ON FUNCTION rewrite_project_uid_for_adoption(BIGINT, TEXT) FROM PUBLIC;

CREATE TABLE issue_labels (
  issue_id   BIGINT NOT NULL REFERENCES issues(id),
  label      TEXT NOT NULL,
  author     TEXT NOT NULL,
  created_at TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
  PRIMARY KEY(issue_id, label),
  CONSTRAINT issue_labels_label_length_check CHECK (length(label) BETWEEN 1 AND 64),
  CONSTRAINT issue_labels_label_charset_check CHECK (label !~ '[^a-z0-9._:-]'),
  CONSTRAINT issue_labels_author_check CHECK (length(trim(author)) > 0)
);
CREATE INDEX idx_issue_labels_label ON issue_labels(label);

CREATE TABLE events (
  id                  BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  uid                 TEXT NOT NULL UNIQUE,
  origin_instance_uid TEXT NOT NULL,
  project_id          BIGINT NOT NULL REFERENCES projects(id),
  project_name        TEXT NOT NULL,
  issue_id            BIGINT REFERENCES issues(id),
  issue_uid           TEXT,
  related_issue_id    BIGINT REFERENCES issues(id),
  related_issue_uid   TEXT,
  type                TEXT NOT NULL,
  actor               TEXT NOT NULL,
  payload             TEXT NOT NULL DEFAULT '{}',
  hlc_physical_ms     BIGINT NOT NULL,
  hlc_counter         BIGINT NOT NULL,
  content_hash        TEXT NOT NULL,
  created_at          TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
  CHECK (length(trim(actor)) > 0),
  CHECK ((payload)::jsonb IS NOT NULL),
  CHECK (length(uid) = 26),
  CHECK (length(origin_instance_uid) = 26),
  CHECK (hlc_physical_ms > 0),
  CHECK (hlc_counter >= 0),
  CHECK (length(content_hash) = 64)
);
CREATE INDEX idx_events_project ON events(project_id, id);
CREATE INDEX idx_events_project_created ON events(project_id, created_at);
CREATE INDEX idx_events_project_type_id ON events(project_id, type text_pattern_ops, id);
CREATE INDEX idx_events_project_events ON events(project_id, id) WHERE type LIKE 'project.%';
CREATE OR REPLACE FUNCTION kata_event_link_uids(
  event_type text,
  event_issue_uid text,
  event_payload text
) RETURNS text[]
LANGUAGE sql IMMUTABLE PARALLEL SAFE COST 10000 AS $$
  SELECT COALESCE(
    CASE
      WHEN event_type IN ('issue.linked', 'issue.unlinked') THEN (
        SELECT ARRAY(
          SELECT DISTINCT uid FROM (
            SELECT event_issue_uid AS uid
            UNION ALL SELECT CASE WHEN jsonb_typeof(p -> 'from_uid') = 'string' THEN p ->> 'from_uid' END
            UNION ALL SELECT CASE WHEN jsonb_typeof(p -> 'to_uid') = 'string' THEN p ->> 'to_uid' END
            UNION ALL SELECT CASE WHEN jsonb_typeof(p -> 'link_from_uid') = 'string' THEN p ->> 'link_from_uid' END
            UNION ALL SELECT CASE WHEN jsonb_typeof(p -> 'link_to_uid') = 'string' THEN p ->> 'link_to_uid' END
          ) u(uid)
          WHERE uid IS NOT NULL AND uid <> ''
        ) FROM (SELECT event_payload::jsonb AS p) s
      )
      WHEN event_type = 'issue.links_changed' THEN (
        SELECT ARRAY(
          SELECT DISTINCT uid FROM (
            SELECT event_issue_uid AS uid
            UNION ALL SELECT CASE WHEN jsonb_typeof(p -> 'parent_set_uid') = 'string' THEN p ->> 'parent_set_uid' END
            UNION ALL SELECT CASE WHEN jsonb_typeof(p -> 'parent_removed_uid') = 'string' THEN p ->> 'parent_removed_uid' END
            UNION ALL SELECT elem #>> '{}' FROM jsonb_array_elements(CASE WHEN jsonb_typeof(p -> 'blocks_added_uids') = 'array' THEN p -> 'blocks_added_uids' ELSE '[]'::jsonb END) AS elem WHERE jsonb_typeof(elem) = 'string'
            UNION ALL SELECT elem #>> '{}' FROM jsonb_array_elements(CASE WHEN jsonb_typeof(p -> 'blocks_removed_uids') = 'array' THEN p -> 'blocks_removed_uids' ELSE '[]'::jsonb END) AS elem WHERE jsonb_typeof(elem) = 'string'
            UNION ALL SELECT elem #>> '{}' FROM jsonb_array_elements(CASE WHEN jsonb_typeof(p -> 'blocked_by_added_uids') = 'array' THEN p -> 'blocked_by_added_uids' ELSE '[]'::jsonb END) AS elem WHERE jsonb_typeof(elem) = 'string'
            UNION ALL SELECT elem #>> '{}' FROM jsonb_array_elements(CASE WHEN jsonb_typeof(p -> 'blocked_by_removed_uids') = 'array' THEN p -> 'blocked_by_removed_uids' ELSE '[]'::jsonb END) AS elem WHERE jsonb_typeof(elem) = 'string'
            UNION ALL SELECT elem #>> '{}' FROM jsonb_array_elements(CASE WHEN jsonb_typeof(p -> 'related_added_uids') = 'array' THEN p -> 'related_added_uids' ELSE '[]'::jsonb END) AS elem WHERE jsonb_typeof(elem) = 'string'
            UNION ALL SELECT elem #>> '{}' FROM jsonb_array_elements(CASE WHEN jsonb_typeof(p -> 'related_removed_uids') = 'array' THEN p -> 'related_removed_uids' ELSE '[]'::jsonb END) AS elem WHERE jsonb_typeof(elem) = 'string'
          ) u(uid)
          WHERE uid IS NOT NULL AND uid <> ''
        ) FROM (SELECT event_payload::jsonb AS p) s
      )
      WHEN event_type IN ('issue.created', 'issue.snapshot') THEN (
        SELECT CASE
          WHEN jsonb_typeof(p -> 'links') = 'array' AND jsonb_array_length(p -> 'links') > 0 THEN ARRAY(
            SELECT DISTINCT uid FROM (
              SELECT event_issue_uid AS uid
              UNION ALL
              SELECT CASE WHEN jsonb_typeof(elem -> 'to_issue_uid') = 'string' THEN elem ->> 'to_issue_uid' END
                FROM jsonb_array_elements(p -> 'links') AS elem
               WHERE jsonb_typeof(elem) = 'object'
            ) u(uid)
            WHERE uid IS NOT NULL AND uid <> ''
          )
          ELSE '{}'::text[]
        END FROM (SELECT event_payload::jsonb AS p) s
      )
      WHEN event_type = 'issue.moved' THEN (
        SELECT CASE
          WHEN jsonb_typeof(p -> 'snapshot') = 'object'
           AND jsonb_typeof(p -> 'snapshot' -> 'links') = 'array'
           AND jsonb_array_length(p -> 'snapshot' -> 'links') > 0 THEN ARRAY(
            SELECT DISTINCT uid FROM (
              SELECT event_issue_uid AS uid
              UNION ALL
              SELECT CASE WHEN jsonb_typeof(elem -> 'to_issue_uid') = 'string' THEN elem ->> 'to_issue_uid' END
                FROM jsonb_array_elements(p -> 'snapshot' -> 'links') AS elem
               WHERE jsonb_typeof(elem) = 'object'
            ) u(uid)
            WHERE uid IS NOT NULL AND uid <> ''
          )
          ELSE '{}'::text[]
        END FROM (SELECT event_payload::jsonb AS p) s
      )
      ELSE '{}'::text[]
    END,
    '{}'::text[]
  )
$$;
CREATE INDEX idx_events_link_uids ON events
  USING GIN (kata_event_link_uids(type, issue_uid, payload))
  WITH (fastupdate = off)
  WHERE type IN ('issue.linked','issue.unlinked','issue.links_changed','issue.created','issue.snapshot','issue.moved')
    AND cardinality(kata_event_link_uids(type, issue_uid, payload)) > 0;
CREATE INDEX idx_events_issue   ON events(issue_id, id) WHERE issue_id IS NOT NULL;
CREATE INDEX idx_events_related ON events(related_issue_id, id) WHERE related_issue_id IS NOT NULL;
CREATE INDEX idx_events_issue_uid ON events(issue_uid) WHERE issue_uid IS NOT NULL;
CREATE INDEX idx_events_issue_uid_id ON events(issue_uid, id) WHERE issue_uid IS NOT NULL;
CREATE INDEX idx_events_issue_status ON events(issue_uid, id) WHERE type IN ('issue.created','issue.snapshot','issue.restated','issue.closed','issue.reopened','issue.moved') OR (type = 'issue.updated' AND (payload::jsonb -> 'status' IS NOT NULL OR payload::jsonb -> 'closed_at' IS NOT NULL));
CREATE INDEX idx_events_moved_from ON events((payload::jsonb->>'from_project_uid'), (payload::jsonb->>'from_short_id')) WHERE type = 'issue.moved';
CREATE INDEX idx_events_moved_from_id ON events((payload::jsonb->>'from_project_uid'), id) WHERE type = 'issue.moved';
CREATE INDEX idx_events_claim_violated ON events(project_id, id) WHERE type = 'claim.violated';
CREATE INDEX idx_events_project_moves ON events(project_id, id) WHERE type = 'issue.moved';
CREATE INDEX idx_events_reset_from ON events((payload::jsonb->>'from_project_uid'), (payload::jsonb->>'from_short_id')) WHERE type = 'sync.reset_required';
CREATE INDEX idx_events_reply_to ON events((payload::jsonb->>'reply_to_uid')) WHERE type = 'issue.commented' AND (payload::jsonb->>'reply_to_uid') IS NOT NULL;
CREATE INDEX idx_events_related_issue_uid ON events(related_issue_uid) WHERE related_issue_uid IS NOT NULL;
CREATE INDEX idx_events_origin_instance ON events(origin_instance_uid);
CREATE INDEX idx_events_origin_project_id
  ON events(origin_instance_uid, project_id, id);
CREATE INDEX idx_events_hlc ON events(hlc_physical_ms, hlc_counter, origin_instance_uid, uid);
CREATE INDEX idx_events_content_hash ON events(content_hash);
CREATE INDEX idx_events_idempotency
  ON events(project_id, (payload::jsonb ->> 'idempotency_key'), created_at)
  WHERE type = 'issue.created' AND (payload::jsonb ->> 'idempotency_key') IS NOT NULL;
CREATE INDEX idx_events_close_idempotency
  ON events(project_id, left(payload::jsonb ->> 'idempotency_key', 256), created_at)
  WHERE type = 'issue.closed' AND (payload::jsonb ->> 'idempotency_key') IS NOT NULL;

CREATE TABLE api_tokens (
  id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  token_hash   TEXT NOT NULL UNIQUE,
  actor        TEXT NOT NULL,
  name         TEXT,
  scope_kind   TEXT,
  scope_project_uid TEXT,
  scope_root_issue_uid TEXT,
  expires_at   TEXT,
  created_at   TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
  last_used_at TEXT,
  revoked_at   TEXT,
  access       TEXT NOT NULL DEFAULT 'write',
  CHECK (length(token_hash) = 64),
  CHECK (length(trim(actor)) > 0),
  CHECK (actor <> 'bootstrap'),
  CHECK (name IS NULL OR length(trim(name)) > 0),
  CONSTRAINT api_tokens_scope_shape CHECK (
    (scope_kind IS NULL AND scope_project_uid IS NULL AND scope_root_issue_uid IS NULL)
    OR
    (scope_kind = 'issue_subtree' AND length(scope_project_uid) = 26
      AND length(scope_root_issue_uid) = 26 AND expires_at IS NOT NULL)
  )
);

CREATE TABLE purge_log (
  id                          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  uid                         TEXT NOT NULL UNIQUE,
  origin_instance_uid         TEXT NOT NULL,
  project_id                  BIGINT NOT NULL,
  purged_issue_id             BIGINT NOT NULL,
  issue_uid                   TEXT,
  project_uid                 TEXT,
  project_name                TEXT NOT NULL,
  issue_title                 TEXT NOT NULL,
  issue_author                TEXT NOT NULL,
  comment_count               BIGINT NOT NULL,
  link_count                  BIGINT NOT NULL,
  label_count                 BIGINT NOT NULL,
  event_count                 BIGINT NOT NULL,
  events_deleted_min_id       BIGINT,
  events_deleted_max_id       BIGINT,
  purge_reset_after_event_id  BIGINT,
  short_id                    TEXT,
  actor                       TEXT NOT NULL,
  reason                      TEXT,
  purged_at                   TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
  CHECK (length(trim(actor)) > 0),
  CHECK (length(uid) = 26),
  CHECK (length(origin_instance_uid) = 26),
  CHECK (
    short_id IS NULL OR (
      length(short_id) BETWEEN 4 AND 26
      AND short_id !~ '[^0-9abcdefghjkmnpqrstvwxyz]'
    )
  )
);
CREATE INDEX idx_purge_log_reset
  ON purge_log(purge_reset_after_event_id) WHERE purge_reset_after_event_id IS NOT NULL;
CREATE INDEX idx_purge_log_project_reset
  ON purge_log(project_id, purge_reset_after_event_id) WHERE purge_reset_after_event_id IS NOT NULL;
CREATE INDEX idx_purge_log_issue  ON purge_log(purged_issue_id);
CREATE INDEX idx_purge_log_issue_uid ON purge_log(issue_uid) WHERE issue_uid IS NOT NULL;
CREATE INDEX idx_purge_log_project_uid ON purge_log(project_uid) WHERE project_uid IS NOT NULL;
CREATE INDEX idx_purge_log_origin_instance ON purge_log(origin_instance_uid);
CREATE INDEX idx_purge_log_short_id
  ON purge_log(project_id, short_id) WHERE short_id IS NOT NULL;

CREATE TABLE project_purge_log (
  id                          BIGSERIAL PRIMARY KEY,
  uid                         TEXT NOT NULL UNIQUE,
  origin_instance_uid         TEXT NOT NULL,
  project_id                  BIGINT NOT NULL,   -- snapshot; no FK so audit survives the delete
  project_uid                 TEXT,               -- snapshot; project row is gone after purge
  project_name                TEXT NOT NULL,      -- snapshot of projects.name at purge time
  issue_count                 BIGINT NOT NULL,
  event_count                 BIGINT NOT NULL,   -- project-local events deleted (project_id = B)
  alias_count                 BIGINT NOT NULL,
  comment_count               BIGINT NOT NULL,
  link_count                  BIGINT NOT NULL,
  label_count                 BIGINT NOT NULL,
  claim_count                 BIGINT NOT NULL,
  pending_claim_request_count BIGINT NOT NULL,
  events_deleted_min_id       BIGINT,            -- min events.id deleted; NULL if none
  events_deleted_max_id       BIGINT,            -- max events.id deleted; NULL if none
  purge_reset_after_event_id  BIGINT,            -- SSE reset cursor; subscribers with cursor < this must reset
  actor                       TEXT NOT NULL,
  reason                      TEXT,
  purged_at                   TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (length(trim(actor)) > 0),
  CHECK (length(uid) = 26),
  CHECK (length(origin_instance_uid) = 26)
);
CREATE INDEX idx_project_purge_log_reset
  ON project_purge_log(purge_reset_after_event_id) WHERE purge_reset_after_event_id IS NOT NULL;
CREATE INDEX idx_project_purge_log_project_reset
  ON project_purge_log(project_id, purge_reset_after_event_id) WHERE purge_reset_after_event_id IS NOT NULL;

-- ----------------------------------------------------------------------
-- Federation tables.
-- ----------------------------------------------------------------------

CREATE TABLE federation_bindings (
  project_id              BIGINT PRIMARY KEY REFERENCES projects(id),
  role                    TEXT NOT NULL CHECK(role IN ('hub','spoke')),
  hub_url                 TEXT NOT NULL DEFAULT '',
  hub_project_id          BIGINT NOT NULL DEFAULT 0,
  hub_project_uid         TEXT NOT NULL,
  replay_horizon_event_id BIGINT NOT NULL DEFAULT 0,
  pull_cursor_event_id    BIGINT NOT NULL DEFAULT 0,
  push_enabled            INTEGER NOT NULL DEFAULT 0 CHECK(push_enabled IN (0,1)),
  push_cursor_event_id    BIGINT NOT NULL DEFAULT 0 CHECK(push_cursor_event_id >= 0),
  bound_actor             TEXT NOT NULL DEFAULT '',
  allow_insecure          INTEGER NOT NULL DEFAULT 0 CHECK(allow_insecure IN (0,1)),
  enabled                 INTEGER NOT NULL DEFAULT 1 CHECK(enabled IN (0,1)),
  created_at              TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
  updated_at              TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
  last_sync_at            TEXT,
  relay_config TEXT,
  replay_generation BIGINT NOT NULL DEFAULT 0,
  CHECK (length(hub_project_uid) = 26),
  CHECK (role = 'hub' OR length(trim(hub_url)) > 0),
  CHECK (role = 'hub' OR hub_project_id > 0),
  CHECK (replay_horizon_event_id >= 0),
  CHECK (pull_cursor_event_id >= 0)
);
CREATE INDEX idx_federation_bindings_role_enabled
  ON federation_bindings(role, enabled);

CREATE TABLE federation_sync_status (
  project_id              BIGINT PRIMARY KEY REFERENCES projects(id),
  last_pull_started_at    TEXT,
  last_pull_success_at    TEXT,
  last_push_started_at    TEXT,
  last_push_success_at    TEXT,
  last_error_at           TEXT,
  last_error              TEXT,
  last_reset_at           TEXT
);

CREATE TABLE issue_sync_bindings (
  id               BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  project_id       BIGINT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  provider         TEXT NOT NULL,
  source_key       TEXT NOT NULL,
  remote_id        TEXT NOT NULL,
  display_name     TEXT NOT NULL,
  config_json      TEXT NOT NULL DEFAULT '{}' CHECK(config_json IS JSON),
  enabled          INTEGER NOT NULL DEFAULT 1 CHECK(enabled IN (0,1)),
  interval_seconds INTEGER NOT NULL,
  last_cursor_at   TEXT,
  created_at       TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
  updated_at       TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
  CHECK (length(trim(provider)) > 0),
  CHECK (length(trim(source_key)) > 0),
  CHECK (length(trim(remote_id)) > 0),
  CHECK (length(trim(display_name)) > 0),
  CHECK (interval_seconds > 0)
);
CREATE UNIQUE INDEX idx_issue_sync_bindings_identity
  ON issue_sync_bindings(project_id, source_key);
CREATE UNIQUE INDEX idx_issue_sync_bindings_provider
  ON issue_sync_bindings(project_id, provider);
CREATE INDEX idx_issue_sync_bindings_due
  ON issue_sync_bindings(enabled, project_id, interval_seconds);

CREATE TABLE issue_sync_status (
  binding_id              BIGINT PRIMARY KEY REFERENCES issue_sync_bindings(id) ON DELETE CASCADE,
  project_id              BIGINT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  sync_started_at         TEXT,
  last_attempt_at         TEXT,
  last_success_at         TEXT,
  last_error_at           TEXT,
  last_error              TEXT,
  last_created           INTEGER NOT NULL DEFAULT 0,
  last_updated           INTEGER NOT NULL DEFAULT 0,
  last_unchanged         INTEGER NOT NULL DEFAULT 0,
  last_comments          INTEGER NOT NULL DEFAULT 0,
  CHECK (last_created >= 0),
  CHECK (last_updated >= 0),
  CHECK (last_unchanged >= 0),
  CHECK (last_comments >= 0)
);
CREATE INDEX idx_issue_sync_status_project
  ON issue_sync_status(project_id);
CREATE INDEX idx_issue_sync_status_due
  ON issue_sync_status(sync_started_at, last_attempt_at);

CREATE OR REPLACE FUNCTION enforce_issue_sync_binding_immutable()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.provider <> OLD.provider THEN
    RAISE EXCEPTION 'issue_sync_bindings.provider is immutable';
  END IF;
  IF NEW.source_key <> OLD.source_key THEN
    RAISE EXCEPTION 'issue_sync_bindings.source_key is immutable';
  END IF;
  IF NEW.remote_id <> OLD.remote_id THEN
    RAISE EXCEPTION 'issue_sync_bindings.remote_id is immutable';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER trg_issue_sync_binding_immutable
BEFORE UPDATE OF provider, source_key, remote_id ON issue_sync_bindings
FOR EACH ROW EXECUTE FUNCTION enforce_issue_sync_binding_immutable();

CREATE TABLE federation_quarantine (
  id             BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  project_id     BIGINT NOT NULL REFERENCES projects(id),
  direction      TEXT NOT NULL CHECK(direction IN ('push','pull')),
  first_event_id BIGINT NOT NULL CHECK(first_event_id >= 0),
  last_event_id  BIGINT NOT NULL CHECK(last_event_id >= first_event_id),
  event_uids     TEXT NOT NULL DEFAULT '[]' CHECK((event_uids)::jsonb IS NOT NULL),
  error          TEXT NOT NULL,
  created_at     TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
  skipped_at     TEXT,
  skipped_by     TEXT,
  skip_reason    TEXT,
  CHECK (length(trim(error)) > 0),
  CHECK (skipped_at IS NULL OR length(trim(skipped_by)) > 0)
);
CREATE UNIQUE INDEX uniq_federation_quarantine_active
  ON federation_quarantine(project_id, direction, first_event_id)
  WHERE skipped_at IS NULL;

CREATE TABLE federation_enrollments (
  id                  BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  token_hash          TEXT NOT NULL UNIQUE,
  spoke_instance_uid  TEXT NOT NULL,
  project_id          BIGINT REFERENCES projects(id),
  capabilities        TEXT NOT NULL,
  bound_actor         TEXT NOT NULL,
  allow_adoption_snapshot_authors INTEGER NOT NULL DEFAULT 0 CHECK(allow_adoption_snapshot_authors IN (0,1)),
  adoption_baseline_open INTEGER NOT NULL DEFAULT 0 CHECK(adoption_baseline_open IN (0,1)),
  adoption_baseline_next_source_event_id BIGINT NOT NULL DEFAULT 0 CHECK(adoption_baseline_next_source_event_id >= 0),
  adoption_baseline_end_source_event_id BIGINT NOT NULL DEFAULT 0 CHECK(adoption_baseline_end_source_event_id >= 0),
  created_at          TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
  updated_at          TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
  revoked_at          TEXT,
  relay_binding_uid TEXT UNIQUE,
  relay_protocol_version INTEGER NOT NULL DEFAULT 0,
  parent_token_id BIGINT REFERENCES api_tokens(id) DEFERRABLE INITIALLY DEFERRED,
  relay_reset_epoch BIGINT NOT NULL DEFAULT 1,
  relay_serve_downstream INTEGER NOT NULL DEFAULT 0,
  CHECK (length(token_hash) = 64),
  CHECK (length(spoke_instance_uid) = 26),
  CHECK (length(trim(capabilities)) > 0),
  CHECK (length(trim(bound_actor)) > 0)
);
CREATE INDEX idx_federation_enrollments_scope
  ON federation_enrollments(project_id, revoked_at);
CREATE INDEX idx_federation_enrollments_spoke
  ON federation_enrollments(spoke_instance_uid);

CREATE TABLE issue_claims (
  id                  BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  claim_uid           TEXT NOT NULL UNIQUE,
  project_id          BIGINT NOT NULL REFERENCES projects(id),
  issue_id            BIGINT NOT NULL REFERENCES issues(id),
  issue_uid           TEXT NOT NULL,
  holder              TEXT NOT NULL,
  holder_instance_uid TEXT NOT NULL,
  client_kind         TEXT NOT NULL DEFAULT '',
  purpose             TEXT NOT NULL DEFAULT '',
  claim_kind          TEXT NOT NULL CHECK(claim_kind IN ('hard','timed')),
  acquired_at         TEXT NOT NULL,
  expires_at          TEXT,
  released_at         TEXT,
  release_reason      TEXT,
  revision            BIGINT NOT NULL DEFAULT 1,
  updated_at          TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
  CHECK (length(claim_uid) = 26),
  CHECK (length(issue_uid) = 26),
  CHECK (length(holder_instance_uid) = 26),
  CHECK (length(trim(holder)) > 0),
  CHECK (claim_kind = 'hard' OR expires_at IS NOT NULL),
  CHECK (claim_kind = 'timed' OR expires_at IS NULL)
);
CREATE UNIQUE INDEX uniq_issue_claims_live_issue
  ON issue_claims(issue_uid)
  WHERE released_at IS NULL;
CREATE INDEX idx_issue_claims_issue ON issue_claims(issue_id);
CREATE INDEX idx_issue_claims_project_issue
  ON issue_claims(project_id, issue_id, released_at);
CREATE INDEX idx_issue_claims_timed_expiry
  ON issue_claims(expires_at)
  WHERE released_at IS NULL AND claim_kind = 'timed';

CREATE TABLE pending_claim_requests (
  id              BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  request_uid     TEXT NOT NULL UNIQUE,
  project_id      BIGINT NOT NULL REFERENCES projects(id),
  issue_id        BIGINT NOT NULL REFERENCES issues(id),
  issue_uid       TEXT NOT NULL,
  holder          TEXT NOT NULL,
  holder_instance_uid TEXT NOT NULL DEFAULT '',
  client_kind     TEXT NOT NULL DEFAULT '',
  claim_kind      TEXT NOT NULL CHECK(claim_kind IN ('hard','timed')),
  ttl_seconds     INTEGER,
  purpose         TEXT NOT NULL DEFAULT '',
  requested_at    TEXT NOT NULL,
  last_attempt_at TEXT,
  last_error      TEXT,
  rejected_at     TEXT,
  resolved_at     TEXT,
  accepted_upstream BOOLEAN NOT NULL DEFAULT FALSE,
  CHECK (length(request_uid) = 26),
  CHECK (length(issue_uid) = 26),
  CHECK (length(trim(holder)) > 0)
);
CREATE UNIQUE INDEX uniq_pending_claim_active
  ON pending_claim_requests(issue_uid, holder_instance_uid, holder, client_kind)
  WHERE rejected_at IS NULL AND resolved_at IS NULL;
CREATE INDEX idx_pending_claim_requests_issue ON pending_claim_requests(issue_id);

-- ----------------------------------------------------------------------
-- FTS surface: separate issue and comment documents with constant-cost writes.
-- FK CASCADE replaces SQLite's issue-delete FTS trigger.
-- ----------------------------------------------------------------------

CREATE TABLE issues_search (
  issue_id   BIGINT PRIMARY KEY REFERENCES issues(id) ON DELETE CASCADE,
  tsv        tsvector NOT NULL,
  title_fold TEXT NOT NULL,
  body_fold  TEXT NOT NULL
);
CREATE INDEX idx_issues_search_tsv ON issues_search USING GIN(tsv);

CREATE OR REPLACE FUNCTION kata_search_text(value text) RETURNS text LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT translate(value, $punct$!"#$%&'()*+,-./:;<=>?@[\]^_`{|}~$punct$, repeat(' ', 32))
$$;

-- Generated from go.kenn.io/kit/search/postgres.FoldBody("value").
DO $$
BEGIN
  IF current_setting('server_encoding') <> 'UTF8' THEN
    RAISE EXCEPTION 'Kata needs a UTF8 database (got %)', current_setting('server_encoding');
  END IF;
  EXECUTE $kata_fold$
    CREATE OR REPLACE FUNCTION kata_fold(value text) RETURNS text
    LANGUAGE sql IMMUTABLE PARALLEL SAFE RETURN CASE WHEN octet_length(value) = char_length(value) OR value COLLATE "und-x-icu" !~ E'[\u00b5\u00c0-\u00c5\u00c7-\u00cf\u00d1-\u00d6\u00d8-\u00dd\u00df-\u00e5\u00e7-\u00ef\u00f1-\u00f6\u00f8-\u00fd\u00ff-\u0125\u0128-\u0130\u0134-\u0137\u0139-\u013e\u0141-\u0149\u014c-\u0151\u0154-\u0165\u0168-\u017f\u01a0\u01a1\u01af\u01b0\u01cd-\u01dc\u01de-\u01e3\u01e6-\u01f0\u01f4\u01f5\u01f8-\u021b\u021e\u021f\u0226-\u0233\u0300-\u036f\u0374\u037e\u0386-\u038a\u038c\u038e-\u0390\u03a3\u03aa-\u03b0\u03c2\u03ca-\u03ce\u03d0\u03d1\u03d3-\u03d6\u03f0\u03f1\u03f5\u0401\u0451\u0483-\u0489\u0587\u0591-\u05bd\u05bf\u05c1\u05c2\u05c4\u05c5\u05c7\u0610-\u061a\u064b-\u065f\u0670\u06d6-\u06dc\u06df-\u06e4\u06e7\u06e8\u06ea-\u06ed\u0711\u0730-\u074a\u07a6-\u07b0\u07eb-\u07f3\u07fd\u0816-\u0819\u081b-\u0823\u0825-\u0827\u0829-\u082d\u0859-\u085b\u0897-\u089f\u08ca-\u08e1\u08e3-\u0903\u093a-\u093c\u093e-\u094f\u0951-\u095f\u0962\u0963\u0981-\u0983\u09bc\u09be-\u09c4\u09c7\u09c8\u09cb-\u09cd\u09d7\u09dc\u09dd\u09df\u09e2\u09e3\u09fe\u0a01-\u0a03\u0a33\u0a36\u0a3c\u0a3e-\u0a42\u0a47\u0a48\u0a4b-\u0a4d\u0a51\u0a59-\u0a5b\u0a5e\u0a70\u0a71\u0a75\u0a81-\u0a83\u0abc\u0abe-\u0ac5\u0ac7-\u0ac9\u0acb-\u0acd\u0ae2\u0ae3\u0afa-\u0aff\u0b01-\u0b03\u0b3c\u0b3e-\u0b44\u0b47\u0b48\u0b4b-\u0b4d\u0b55-\u0b57\u0b5c\u0b5d\u0b62\u0b63\u0b82\u0bbe-\u0bc2\u0bc6-\u0bc8\u0bca-\u0bcd\u0bd7\u0c00-\u0c04\u0c3c\u0c3e-\u0c44\u0c46-\u0c48\u0c4a-\u0c4d\u0c55\u0c56\u0c62\u0c63\u0c81-\u0c83\u0cbc\u0cbe-\u0cc4\u0cc6-\u0cc8\u0cca-\u0ccd\u0cd5\u0cd6\u0ce2\u0ce3\u0cf3\u0d00-\u0d03\u0d3b\u0d3c\u0d3e-\u0d44\u0d46-\u0d48\u0d4a-\u0d4d\u0d57\u0d62\u0d63\u0d81-\u0d83\u0dca\u0dcf-\u0dd4\u0dd6\u0dd8-\u0ddf\u0df2\u0df3\u0e31\u0e34-\u0e3a\u0e47-\u0e4e\u0eb1\u0eb4-\u0ebc\u0ec8-\u0ece\u0f18\u0f19\u0f35\u0f37\u0f39\u0f3e\u0f3f\u0f43\u0f4d\u0f52\u0f57\u0f5c\u0f69\u0f71-\u0f84\u0f86\u0f87\u0f8d-\u0f97\u0f99-\u0fbc\u0fc6\u102b-\u103e\u1056-\u1059\u105e-\u1060\u1062-\u1064\u1067-\u106d\u1071-\u1074\u1082-\u108d\u108f\u109a-\u109d\u1161-\u1175\u11a8-\u11c2\u135d-\u135f\u13a0-\u13f5\u13f8-\u13fd\u1712-\u1715\u1732-\u1734\u1752\u1753\u1772\u1773\u17b4-\u17d3\u17dd\u180b-\u180d\u180f\u1885\u1886\u18a9\u1920-\u192b\u1930-\u193b\u1a17-\u1a1b\u1a55-\u1a5e\u1a60-\u1a7c\u1a7f\u1ab0-\u1add\u1ae0-\u1aeb\u1b00-\u1b04\u1b34-\u1b44\u1b6b-\u1b73\u1b80-\u1b82\u1ba1-\u1bad\u1be6-\u1bf3\u1c24-\u1c37\u1c80-\u1c89\u1cd0-\u1cd2\u1cd4-\u1ce8\u1ced\u1cf4\u1cf7-\u1cf9\u1dc0-\u1e9b\u1e9e\u1ea0-\u1ef9\u1f00-\u1f15\u1f18-\u1f1d\u1f20-\u1f45\u1f48-\u1f4d\u1f50-\u1f57\u1f59\u1f5b\u1f5d\u1f5f-\u1f7d\u1f80-\u1fb4\u1fb6-\u1fbc\u1fbe\u1fc2-\u1fc4\u1fc6-\u1fcc\u1fd0-\u1fd3\u1fd6-\u1fdb\u1fe0-\u1fec\u1fee\u1fef\u1ff2-\u1ff4\u1ff6-\u1ffd\u2000\u2001\u20d0-\u20f0\u212b\u2329\u232a\u2adc\u2cef-\u2cf1\u2d7f\u2de0-\u2dff\u302a-\u302f\u3099\u309a\ua66f-\ua672\ua674-\ua67d\ua69e\ua69f\ua6f0\ua6f1\ua7cb\ua7cc\ua7ce\ua7d2\ua7d4\ua7da\ua7dc\ua802\ua806\ua80b\ua823-\ua827\ua82c\ua880\ua881\ua8b4-\ua8c5\ua8e0-\ua8f1\ua8ff\ua926-\ua92d\ua947-\ua953\ua980-\ua983\ua9b3-\ua9c0\ua9e5\uaa29-\uaa36\uaa43\uaa4c\uaa4d\uaa7b-\uaa7d\uaab0\uaab2-\uaab4\uaab7\uaab8\uaabe\uaabf\uaac1\uaaeb-\uaaef\uaaf5\uaaf6\uab70-\uabbf\uabe3-\uabea\uabec\uabed\uf900-\ufa0d\ufa10\ufa12\ufa15-\ufa1e\ufa20\ufa22\ufa25\ufa26\ufa2a-\ufa6d\ufa70-\ufad9\ufb00-\ufb06\ufb13-\ufb17\ufb1d-\ufb1f\ufb2a-\ufb36\ufb38-\ufb3c\ufb3e\ufb40\ufb41\ufb43\ufb44\ufb46-\ufb4e\ufe00-\ufe0f\ufe20-\ufe2f\uff10-\uff19\uff21-\uff3a\uff41-\uff5a\U000101fd\U000102e0\U00010376-\U0001037a\U00010a01-\U00010a03\U00010a05\U00010a06\U00010a0c-\U00010a0f\U00010a38-\U00010a3a\U00010a3f\U00010ae5\U00010ae6\U00010d24-\U00010d27\U00010d50-\U00010d65\U00010d69-\U00010d6d\U00010eab\U00010eac\U00010efa-\U00010eff\U00010f46-\U00010f50\U00010f82-\U00010f85\U00011000-\U00011002\U00011038-\U00011046\U00011070\U00011073\U00011074\U0001107f-\U00011082\U000110b0-\U000110ba\U000110c2\U00011100-\U00011102\U00011127-\U00011134\U00011145\U00011146\U00011173\U00011180-\U00011182\U000111b3-\U000111c0\U000111c9-\U000111cc\U000111ce\U000111cf\U0001122c-\U00011237\U0001123e\U00011241\U000112df-\U000112ea\U00011300-\U00011303\U0001133b\U0001133c\U0001133e-\U00011344\U00011347\U00011348\U0001134b-\U0001134d\U00011357\U00011362\U00011363\U00011366-\U0001136c\U00011370-\U00011374\U000113b8-\U000113c0\U000113c2\U000113c5\U000113c7-\U000113ca\U000113cc-\U000113d0\U000113d2\U000113e1\U000113e2\U00011435-\U00011446\U0001145e\U000114b0-\U000114c3\U000115af-\U000115b5\U000115b8-\U000115c0\U000115dc\U000115dd\U00011630-\U00011640\U000116ab-\U000116b7\U0001171d-\U0001172b\U0001182c-\U0001183a\U00011930-\U00011935\U00011937\U00011938\U0001193b-\U0001193e\U00011940\U00011942\U00011943\U000119d1-\U000119d7\U000119da-\U000119e0\U000119e4\U00011a01-\U00011a0a\U00011a33-\U00011a39\U00011a3b-\U00011a3e\U00011a47\U00011a51-\U00011a5b\U00011a8a-\U00011a99\U00011b60-\U00011b67\U00011c2f-\U00011c36\U00011c38-\U00011c3f\U00011c92-\U00011ca7\U00011ca9-\U00011cb6\U00011d31-\U00011d36\U00011d3a\U00011d3c\U00011d3d\U00011d3f-\U00011d45\U00011d47\U00011d8a-\U00011d8e\U00011d90\U00011d91\U00011d93-\U00011d97\U00011ef3-\U00011ef6\U00011f00\U00011f01\U00011f03\U00011f34-\U00011f3a\U00011f3e-\U00011f42\U00011f5a\U00013440\U00013447-\U00013455\U0001611e-\U0001612f\U00016af0-\U00016af4\U00016b30-\U00016b36\U00016d67\U00016d68\U00016ea0-\U00016eb8\U00016f4f\U00016f51-\U00016f87\U00016f8f-\U00016f92\U00016fe4\U00016ff0\U00016ff1\U0001bc9d\U0001bc9e\U0001cf00-\U0001cf2d\U0001cf30-\U0001cf46\U0001d15e-\U0001d169\U0001d16d-\U0001d172\U0001d17b-\U0001d182\U0001d185-\U0001d18b\U0001d1aa-\U0001d1ad\U0001d1bb-\U0001d1c0\U0001d242-\U0001d244\U0001da00-\U0001da36\U0001da3b-\U0001da6c\U0001da75\U0001da84\U0001da9b-\U0001da9f\U0001daa1-\U0001daaf\U0001e000-\U0001e006\U0001e008-\U0001e018\U0001e01b-\U0001e021\U0001e023\U0001e024\U0001e026-\U0001e02a\U0001e08f\U0001e130-\U0001e136\U0001e2ae\U0001e2ec-\U0001e2ef\U0001e4ec-\U0001e4ef\U0001e5ee\U0001e5ef\U0001e6e3\U0001e6e6\U0001e6ee\U0001e6ef\U0001e6f5\U0001e8d0-\U0001e8d6\U0001e944-\U0001e94a\U0002f800-\U0002fa1d\U000e0100-\U000e01ef]' THEN lower(value COLLATE "und-x-icu") WHEN value COLLATE "und-x-icu" !~ E'[\u00b5\u00d8\u00df\u00f8\u0110\u0111\u0141\u0142\u0149\u017f\u01fe\u01ff\u0345\u03a3\u03c2\u03d0\u03d1\u03d5\u03d6\u03f0\u03f1\u03f5\u0587\u13a0-\u13f5\u13f8-\u13fd\u1c80-\u1c89\u1e9a\u1e9b\u1e9e\u1f80-\u1faf\u1fb2-\u1fb4\u1fb7\u1fbc\u1fc2-\u1fc4\u1fc7\u1fcc\u1ff2-\u1ff4\u1ff7\u1ffc\ua7cb\ua7cc\ua7ce\ua7d2\ua7d4\ua7da\ua7dc\uab70-\uabbf\ufb00-\ufb06\ufb13-\ufb17\uff10-\uff19\uff21-\uff3a\uff41-\uff5a\U00010d50-\U00010d65\U00016ea0-\U00016eb8]' THEN normalize(lower(reverse(regexp_replace(reverse(regexp_replace(normalize(value COLLATE "und-x-icu", NFD), E'([A-Za-z\u00aa\u00ba\u00c6\u00d0\u00d8\u00de\u00df\u00e6\u00f0\u00f8\u00fe\u0110\u0111\u0126\u0127\u0131-\u0133\u0138\u013f-\u0142\u0149-\u014b\u0152\u0153\u0166\u0167\u017f-\u019f\u01a2-\u01ae\u01b1-\u01cc\u01dd\u01e4\u01e5\u01f1-\u01f3\u01f6\u01f7\u021c\u021d\u0220-\u0225\u0234-\u02b8\u02e0-\u02e4\u0370-\u0373\u0376\u0377\u037a-\u037d\u037f\u0391-\u03a1\u03a3-\u03a9\u03b1-\u03c9\u03cf-\u03d2\u03d5-\u03e1\u03f0-\u03f5\u03f7-\u03ff\u1d00-\u1d2a\u1d2c-\u1d77\u1d79-\u1dbf\u1e9a\u1e9c-\u1e9f\u1efa-\u1eff\u2071\u207f\u2090-\u209c\u2132\u214e\u2183\u2184\u2c60-\u2c7f\ua722-\ua787\ua78b-\ua7dc\ua7f1-\ua7ff\uab30-\uab5a\uab5c-\uab69\ufb00-\ufb06\uff21-\uff3a\uff41-\uff5a\U00010780-\U00010785\U00010787-\U000107b0\U000107b2-\U000107ba\U0001df00-\U0001df1e\U0001df25-\U0001df2a])[\u0300-\u036f\u0483-\u0487\u0591-\u05bd\u05bf\u05c1\u05c2\u05c4\u05c5\u05c7\u0610-\u061a\u064b-\u065f\u0670\u06d6-\u06dc\u06df-\u06e4\u06e7\u06e8\u06ea-\u06ed\u0711\u0730-\u074a\u07a6-\u07b0\u07eb-\u07f3\u07fd\u0816-\u0819\u081b-\u0823\u0825-\u0827\u0829-\u082d\u0859-\u085b\u0897-\u089f\u08ca-\u08e1\u08e3-\u0902\u093a\u093c\u0941-\u0948\u094d\u0951-\u0957\u0962\u0963\u0981\u09bc\u09c1-\u09c4\u09cd\u09e2\u09e3\u09fe\u0a01\u0a02\u0a3c\u0a41\u0a42\u0a47\u0a48\u0a4b-\u0a4d\u0a51\u0a70\u0a71\u0a75\u0a81\u0a82\u0abc\u0ac1-\u0ac5\u0ac7\u0ac8\u0acd\u0ae2\u0ae3\u0afa-\u0aff\u0b01\u0b3c\u0b3f\u0b41-\u0b44\u0b4d\u0b55\u0b56\u0b62\u0b63\u0b82\u0bc0\u0bcd\u0c00\u0c04\u0c3c\u0c3e-\u0c40\u0c46-\u0c48\u0c4a-\u0c4d\u0c55\u0c56\u0c62\u0c63\u0c81\u0cbc\u0cbf\u0cc6\u0ccc\u0ccd\u0ce2\u0ce3\u0d00\u0d01\u0d3b\u0d3c\u0d41-\u0d44\u0d4d\u0d62\u0d63\u0d81\u0dca\u0dd2-\u0dd4\u0dd6\u0e31\u0e34-\u0e3a\u0e47-\u0e4e\u0eb1\u0eb4-\u0ebc\u0ec8-\u0ece\u0f18\u0f19\u0f35\u0f37\u0f39\u0f71-\u0f7e\u0f80-\u0f84\u0f86\u0f87\u0f8d-\u0f97\u0f99-\u0fbc\u0fc6\u102d-\u1030\u1032-\u1037\u1039\u103a\u103d\u103e\u1058\u1059\u105e-\u1060\u1071-\u1074\u1082\u1085\u1086\u108d\u109d\u135d-\u135f\u1712-\u1714\u1732\u1733\u1752\u1753\u1772\u1773\u17b4\u17b5\u17b7-\u17bd\u17c6\u17c9-\u17d3\u17dd\u180b-\u180d\u180f\u1885\u1886\u18a9\u1920-\u1922\u1927\u1928\u1932\u1939-\u193b\u1a17\u1a18\u1a1b\u1a56\u1a58-\u1a5e\u1a60\u1a62\u1a65-\u1a6c\u1a73-\u1a7c\u1a7f\u1ab0-\u1abd\u1abf-\u1add\u1ae0-\u1aeb\u1b00-\u1b03\u1b34\u1b36-\u1b3a\u1b3c\u1b42\u1b6b-\u1b73\u1b80\u1b81\u1ba2-\u1ba5\u1ba8\u1ba9\u1bab-\u1bad\u1be6\u1be8\u1be9\u1bed\u1bef-\u1bf1\u1c2c-\u1c33\u1c36\u1c37\u1cd0-\u1cd2\u1cd4-\u1ce0\u1ce2-\u1ce8\u1ced\u1cf4\u1cf8\u1cf9\u1dc0-\u1dff\u20d0-\u20dc\u20e1\u20e5-\u20f0\u2cef-\u2cf1\u2d7f\u2de0-\u2dff\u302a-\u302d\u3099\u309a\ua66f\ua674-\ua67d\ua69e\ua69f\ua6f0\ua6f1\ua802\ua806\ua80b\ua825\ua826\ua82c\ua8c4\ua8c5\ua8e0-\ua8f1\ua8ff\ua926-\ua92d\ua947-\ua951\ua980-\ua982\ua9b3\ua9b6-\ua9b9\ua9bc\ua9bd\ua9e5\uaa29-\uaa2e\uaa31\uaa32\uaa35\uaa36\uaa43\uaa4c\uaa7c\uaab0\uaab2-\uaab4\uaab7\uaab8\uaabe\uaabf\uaac1\uaaec\uaaed\uaaf6\uabe5\uabe8\uabed\ufb1e\ufe00-\ufe0f\ufe20-\ufe2f\U000101fd\U000102e0\U00010376-\U0001037a\U00010a01-\U00010a03\U00010a05\U00010a06\U00010a0c-\U00010a0f\U00010a38-\U00010a3a\U00010a3f\U00010ae5\U00010ae6\U00010d24-\U00010d27\U00010d69-\U00010d6d\U00010eab\U00010eac\U00010efa-\U00010eff\U00010f46-\U00010f50\U00010f82-\U00010f85\U00011001\U00011038-\U00011046\U00011070\U00011073\U00011074\U0001107f-\U00011081\U000110b3-\U000110b6\U000110b9\U000110ba\U000110c2\U00011100-\U00011102\U00011127-\U0001112b\U0001112d-\U00011134\U00011173\U00011180\U00011181\U000111b6-\U000111be\U000111c9-\U000111cc\U000111cf\U0001122f-\U00011231\U00011234\U00011236\U00011237\U0001123e\U00011241\U000112df\U000112e3-\U000112ea\U00011300\U00011301\U0001133b\U0001133c\U00011340\U00011366-\U0001136c\U00011370-\U00011374\U000113bb-\U000113c0\U000113ce\U000113d0\U000113d2\U000113e1\U000113e2\U00011438-\U0001143f\U00011442-\U00011444\U00011446\U0001145e\U000114b3-\U000114b8\U000114ba\U000114bf\U000114c0\U000114c2\U000114c3\U000115b2-\U000115b5\U000115bc\U000115bd\U000115bf\U000115c0\U000115dc\U000115dd\U00011633-\U0001163a\U0001163d\U0001163f\U00011640\U000116ab\U000116ad\U000116b0-\U000116b5\U000116b7\U0001171d\U0001171f\U00011722-\U00011725\U00011727-\U0001172b\U0001182f-\U00011837\U00011839\U0001183a\U0001193b\U0001193c\U0001193e\U00011943\U000119d4-\U000119d7\U000119da\U000119db\U000119e0\U00011a01-\U00011a0a\U00011a33-\U00011a38\U00011a3b-\U00011a3e\U00011a47\U00011a51-\U00011a56\U00011a59-\U00011a5b\U00011a8a-\U00011a96\U00011a98\U00011a99\U00011b60\U00011b62-\U00011b64\U00011b66\U00011c30-\U00011c36\U00011c38-\U00011c3d\U00011c3f\U00011c92-\U00011ca7\U00011caa-\U00011cb0\U00011cb2\U00011cb3\U00011cb5\U00011cb6\U00011d31-\U00011d36\U00011d3a\U00011d3c\U00011d3d\U00011d3f-\U00011d45\U00011d47\U00011d90\U00011d91\U00011d95\U00011d97\U00011ef3\U00011ef4\U00011f00\U00011f01\U00011f36-\U00011f3a\U00011f40\U00011f42\U00011f5a\U00013440\U00013447-\U00013455\U0001611e-\U00016129\U0001612d-\U0001612f\U00016af0-\U00016af4\U00016b30-\U00016b36\U00016f4f\U00016f8f-\U00016f92\U00016fe4\U0001bc9d\U0001bc9e\U0001cf00-\U0001cf2d\U0001cf30-\U0001cf46\U0001d167-\U0001d169\U0001d17b-\U0001d182\U0001d185-\U0001d18b\U0001d1aa-\U0001d1ad\U0001d242-\U0001d244\U0001da00-\U0001da36\U0001da3b-\U0001da6c\U0001da75\U0001da84\U0001da9b-\U0001da9f\U0001daa1-\U0001daaf\U0001e000-\U0001e006\U0001e008-\U0001e018\U0001e01b-\U0001e021\U0001e023\U0001e024\U0001e026-\U0001e02a\U0001e08f\U0001e130-\U0001e136\U0001e2ae\U0001e2ec-\U0001e2ef\U0001e4ec-\U0001e4ef\U0001e5ee\U0001e5ef\U0001e6e3\U0001e6e6\U0001e6ee\U0001e6ef\U0001e6f5\U0001e8d0-\U0001e8d6\U0001e944-\U0001e94a\U000e0100-\U000e01ef]+', E'\x5c1', 'g')), E'\u0308(\x3f=[\u0300-\u036f\u0483-\u0487\u0591-\u05bd\u05bf\u05c1\u05c2\u05c4\u05c5\u05c7\u0610-\u061a\u064b-\u065f\u0670\u06d6-\u06dc\u06df-\u06e4\u06e7\u06e8\u06ea-\u06ed\u0711\u0730-\u074a\u07a6-\u07b0\u07eb-\u07f3\u07fd\u0816-\u0819\u081b-\u0823\u0825-\u0827\u0829-\u082d\u0859-\u085b\u0897-\u089f\u08ca-\u08e1\u08e3-\u0902\u093a\u093c\u0941-\u0948\u094d\u0951-\u0957\u0962\u0963\u0981\u09bc\u09c1-\u09c4\u09cd\u09e2\u09e3\u09fe\u0a01\u0a02\u0a3c\u0a41\u0a42\u0a47\u0a48\u0a4b-\u0a4d\u0a51\u0a70\u0a71\u0a75\u0a81\u0a82\u0abc\u0ac1-\u0ac5\u0ac7\u0ac8\u0acd\u0ae2\u0ae3\u0afa-\u0aff\u0b01\u0b3c\u0b3f\u0b41-\u0b44\u0b4d\u0b55\u0b56\u0b62\u0b63\u0b82\u0bc0\u0bcd\u0c00\u0c04\u0c3c\u0c3e-\u0c40\u0c46-\u0c48\u0c4a-\u0c4d\u0c55\u0c56\u0c62\u0c63\u0c81\u0cbc\u0cbf\u0cc6\u0ccc\u0ccd\u0ce2\u0ce3\u0d00\u0d01\u0d3b\u0d3c\u0d41-\u0d44\u0d4d\u0d62\u0d63\u0d81\u0dca\u0dd2-\u0dd4\u0dd6\u0e31\u0e34-\u0e3a\u0e47-\u0e4e\u0eb1\u0eb4-\u0ebc\u0ec8-\u0ece\u0f18\u0f19\u0f35\u0f37\u0f39\u0f71-\u0f7e\u0f80-\u0f84\u0f86\u0f87\u0f8d-\u0f97\u0f99-\u0fbc\u0fc6\u102d-\u1030\u1032-\u1037\u1039\u103a\u103d\u103e\u1058\u1059\u105e-\u1060\u1071-\u1074\u1082\u1085\u1086\u108d\u109d\u135d-\u135f\u1712-\u1714\u1732\u1733\u1752\u1753\u1772\u1773\u17b4\u17b5\u17b7-\u17bd\u17c6\u17c9-\u17d3\u17dd\u180b-\u180d\u180f\u1885\u1886\u18a9\u1920-\u1922\u1927\u1928\u1932\u1939-\u193b\u1a17\u1a18\u1a1b\u1a56\u1a58-\u1a5e\u1a60\u1a62\u1a65-\u1a6c\u1a73-\u1a7c\u1a7f\u1ab0-\u1abd\u1abf-\u1add\u1ae0-\u1aeb\u1b00-\u1b03\u1b34\u1b36-\u1b3a\u1b3c\u1b42\u1b6b-\u1b73\u1b80\u1b81\u1ba2-\u1ba5\u1ba8\u1ba9\u1bab-\u1bad\u1be6\u1be8\u1be9\u1bed\u1bef-\u1bf1\u1c2c-\u1c33\u1c36\u1c37\u1cd0-\u1cd2\u1cd4-\u1ce0\u1ce2-\u1ce8\u1ced\u1cf4\u1cf8\u1cf9\u1dc0-\u1dff\u20d0-\u20dc\u20e1\u20e5-\u20f0\u2cef-\u2cf1\u2d7f\u2de0-\u2dff\u302a-\u302d\u3099\u309a\ua66f\ua674-\ua67d\ua69e\ua69f\ua6f0\ua6f1\ua802\ua806\ua80b\ua825\ua826\ua82c\ua8c4\ua8c5\ua8e0-\ua8f1\ua8ff\ua926-\ua92d\ua947-\ua951\ua980-\ua982\ua9b3\ua9b6-\ua9b9\ua9bc\ua9bd\ua9e5\uaa29-\uaa2e\uaa31\uaa32\uaa35\uaa36\uaa43\uaa4c\uaa7c\uaab0\uaab2-\uaab4\uaab7\uaab8\uaabe\uaabf\uaac1\uaaec\uaaed\uaaf6\uabe5\uabe8\uabed\ufb1e\ufe00-\ufe0f\ufe20-\ufe2f\U000101fd\U000102e0\U00010376-\U0001037a\U00010a01-\U00010a03\U00010a05\U00010a06\U00010a0c-\U00010a0f\U00010a38-\U00010a3a\U00010a3f\U00010ae5\U00010ae6\U00010d24-\U00010d27\U00010d69-\U00010d6d\U00010eab\U00010eac\U00010efa-\U00010eff\U00010f46-\U00010f50\U00010f82-\U00010f85\U00011001\U00011038-\U00011046\U00011070\U00011073\U00011074\U0001107f-\U00011081\U000110b3-\U000110b6\U000110b9\U000110ba\U000110c2\U00011100-\U00011102\U00011127-\U0001112b\U0001112d-\U00011134\U00011173\U00011180\U00011181\U000111b6-\U000111be\U000111c9-\U000111cc\U000111cf\U0001122f-\U00011231\U00011234\U00011236\U00011237\U0001123e\U00011241\U000112df\U000112e3-\U000112ea\U00011300\U00011301\U0001133b\U0001133c\U00011340\U00011366-\U0001136c\U00011370-\U00011374\U000113bb-\U000113c0\U000113ce\U000113d0\U000113d2\U000113e1\U000113e2\U00011438-\U0001143f\U00011442-\U00011444\U00011446\U0001145e\U000114b3-\U000114b8\U000114ba\U000114bf\U000114c0\U000114c2\U000114c3\U000115b2-\U000115b5\U000115bc\U000115bd\U000115bf\U000115c0\U000115dc\U000115dd\U00011633-\U0001163a\U0001163d\U0001163f\U00011640\U000116ab\U000116ad\U000116b0-\U000116b5\U000116b7\U0001171d\U0001171f\U00011722-\U00011725\U00011727-\U0001172b\U0001182f-\U00011837\U00011839\U0001183a\U0001193b\U0001193c\U0001193e\U00011943\U000119d4-\U000119d7\U000119da\U000119db\U000119e0\U00011a01-\U00011a0a\U00011a33-\U00011a38\U00011a3b-\U00011a3e\U00011a47\U00011a51-\U00011a56\U00011a59-\U00011a5b\U00011a8a-\U00011a96\U00011a98\U00011a99\U00011b60\U00011b62-\U00011b64\U00011b66\U00011c30-\U00011c36\U00011c38-\U00011c3d\U00011c3f\U00011c92-\U00011ca7\U00011caa-\U00011cb0\U00011cb2\U00011cb3\U00011cb5\U00011cb6\U00011d31-\U00011d36\U00011d3a\U00011d3c\U00011d3d\U00011d3f-\U00011d45\U00011d47\U00011d90\U00011d91\U00011d95\U00011d97\U00011ef3\U00011ef4\U00011f00\U00011f01\U00011f36-\U00011f3a\U00011f40\U00011f42\U00011f5a\U00013440\U00013447-\U00013455\U0001611e-\U00016129\U0001612d-\U0001612f\U00016af0-\U00016af4\U00016b30-\U00016b36\U00016f4f\U00016f8f-\U00016f92\U00016fe4\U0001bc9d\U0001bc9e\U0001cf00-\U0001cf2d\U0001cf30-\U0001cf46\U0001d167-\U0001d169\U0001d17b-\U0001d182\U0001d185-\U0001d18b\U0001d1aa-\U0001d1ad\U0001d242-\U0001d244\U0001da00-\U0001da36\U0001da3b-\U0001da6c\U0001da75\U0001da84\U0001da9b-\U0001da9f\U0001daa1-\U0001daaf\U0001e000-\U0001e006\U0001e008-\U0001e018\U0001e01b-\U0001e021\U0001e023\U0001e024\U0001e026-\U0001e02a\U0001e08f\U0001e130-\U0001e136\U0001e2ae\U0001e2ec-\U0001e2ef\U0001e4ec-\U0001e4ef\U0001e5ee\U0001e5ef\U0001e6e3\U0001e6e6\U0001e6ee\U0001e6ef\U0001e6f5\U0001e8d0-\U0001e8d6\U0001e944-\U0001e94a\U000e0100-\U000e01ef]*[\u0435\u0415])', '', 'g'))), NFC) ELSE normalize(replace(replace(replace(replace(replace(replace(replace(replace(replace(replace(replace(replace(replace(replace(replace(replace(translate(lower(reverse(regexp_replace(reverse(regexp_replace(normalize(value COLLATE "und-x-icu", NFD), E'([A-Za-z\u00aa\u00ba\u00c6\u00d0\u00d8\u00de\u00df\u00e6\u00f0\u00f8\u00fe\u0110\u0111\u0126\u0127\u0131-\u0133\u0138\u013f-\u0142\u0149-\u014b\u0152\u0153\u0166\u0167\u017f-\u019f\u01a2-\u01ae\u01b1-\u01cc\u01dd\u01e4\u01e5\u01f1-\u01f3\u01f6\u01f7\u021c\u021d\u0220-\u0225\u0234-\u02b8\u02e0-\u02e4\u0370-\u0373\u0376\u0377\u037a-\u037d\u037f\u0391-\u03a1\u03a3-\u03a9\u03b1-\u03c9\u03cf-\u03d2\u03d5-\u03e1\u03f0-\u03f5\u03f7-\u03ff\u1d00-\u1d2a\u1d2c-\u1d77\u1d79-\u1dbf\u1e9a\u1e9c-\u1e9f\u1efa-\u1eff\u2071\u207f\u2090-\u209c\u2132\u214e\u2183\u2184\u2c60-\u2c7f\ua722-\ua787\ua78b-\ua7dc\ua7f1-\ua7ff\uab30-\uab5a\uab5c-\uab69\ufb00-\ufb06\uff21-\uff3a\uff41-\uff5a\U00010780-\U00010785\U00010787-\U000107b0\U000107b2-\U000107ba\U0001df00-\U0001df1e\U0001df25-\U0001df2a])[\u0300-\u036f\u0483-\u0487\u0591-\u05bd\u05bf\u05c1\u05c2\u05c4\u05c5\u05c7\u0610-\u061a\u064b-\u065f\u0670\u06d6-\u06dc\u06df-\u06e4\u06e7\u06e8\u06ea-\u06ed\u0711\u0730-\u074a\u07a6-\u07b0\u07eb-\u07f3\u07fd\u0816-\u0819\u081b-\u0823\u0825-\u0827\u0829-\u082d\u0859-\u085b\u0897-\u089f\u08ca-\u08e1\u08e3-\u0902\u093a\u093c\u0941-\u0948\u094d\u0951-\u0957\u0962\u0963\u0981\u09bc\u09c1-\u09c4\u09cd\u09e2\u09e3\u09fe\u0a01\u0a02\u0a3c\u0a41\u0a42\u0a47\u0a48\u0a4b-\u0a4d\u0a51\u0a70\u0a71\u0a75\u0a81\u0a82\u0abc\u0ac1-\u0ac5\u0ac7\u0ac8\u0acd\u0ae2\u0ae3\u0afa-\u0aff\u0b01\u0b3c\u0b3f\u0b41-\u0b44\u0b4d\u0b55\u0b56\u0b62\u0b63\u0b82\u0bc0\u0bcd\u0c00\u0c04\u0c3c\u0c3e-\u0c40\u0c46-\u0c48\u0c4a-\u0c4d\u0c55\u0c56\u0c62\u0c63\u0c81\u0cbc\u0cbf\u0cc6\u0ccc\u0ccd\u0ce2\u0ce3\u0d00\u0d01\u0d3b\u0d3c\u0d41-\u0d44\u0d4d\u0d62\u0d63\u0d81\u0dca\u0dd2-\u0dd4\u0dd6\u0e31\u0e34-\u0e3a\u0e47-\u0e4e\u0eb1\u0eb4-\u0ebc\u0ec8-\u0ece\u0f18\u0f19\u0f35\u0f37\u0f39\u0f71-\u0f7e\u0f80-\u0f84\u0f86\u0f87\u0f8d-\u0f97\u0f99-\u0fbc\u0fc6\u102d-\u1030\u1032-\u1037\u1039\u103a\u103d\u103e\u1058\u1059\u105e-\u1060\u1071-\u1074\u1082\u1085\u1086\u108d\u109d\u135d-\u135f\u1712-\u1714\u1732\u1733\u1752\u1753\u1772\u1773\u17b4\u17b5\u17b7-\u17bd\u17c6\u17c9-\u17d3\u17dd\u180b-\u180d\u180f\u1885\u1886\u18a9\u1920-\u1922\u1927\u1928\u1932\u1939-\u193b\u1a17\u1a18\u1a1b\u1a56\u1a58-\u1a5e\u1a60\u1a62\u1a65-\u1a6c\u1a73-\u1a7c\u1a7f\u1ab0-\u1abd\u1abf-\u1add\u1ae0-\u1aeb\u1b00-\u1b03\u1b34\u1b36-\u1b3a\u1b3c\u1b42\u1b6b-\u1b73\u1b80\u1b81\u1ba2-\u1ba5\u1ba8\u1ba9\u1bab-\u1bad\u1be6\u1be8\u1be9\u1bed\u1bef-\u1bf1\u1c2c-\u1c33\u1c36\u1c37\u1cd0-\u1cd2\u1cd4-\u1ce0\u1ce2-\u1ce8\u1ced\u1cf4\u1cf8\u1cf9\u1dc0-\u1dff\u20d0-\u20dc\u20e1\u20e5-\u20f0\u2cef-\u2cf1\u2d7f\u2de0-\u2dff\u302a-\u302d\u3099\u309a\ua66f\ua674-\ua67d\ua69e\ua69f\ua6f0\ua6f1\ua802\ua806\ua80b\ua825\ua826\ua82c\ua8c4\ua8c5\ua8e0-\ua8f1\ua8ff\ua926-\ua92d\ua947-\ua951\ua980-\ua982\ua9b3\ua9b6-\ua9b9\ua9bc\ua9bd\ua9e5\uaa29-\uaa2e\uaa31\uaa32\uaa35\uaa36\uaa43\uaa4c\uaa7c\uaab0\uaab2-\uaab4\uaab7\uaab8\uaabe\uaabf\uaac1\uaaec\uaaed\uaaf6\uabe5\uabe8\uabed\ufb1e\ufe00-\ufe0f\ufe20-\ufe2f\U000101fd\U000102e0\U00010376-\U0001037a\U00010a01-\U00010a03\U00010a05\U00010a06\U00010a0c-\U00010a0f\U00010a38-\U00010a3a\U00010a3f\U00010ae5\U00010ae6\U00010d24-\U00010d27\U00010d69-\U00010d6d\U00010eab\U00010eac\U00010efa-\U00010eff\U00010f46-\U00010f50\U00010f82-\U00010f85\U00011001\U00011038-\U00011046\U00011070\U00011073\U00011074\U0001107f-\U00011081\U000110b3-\U000110b6\U000110b9\U000110ba\U000110c2\U00011100-\U00011102\U00011127-\U0001112b\U0001112d-\U00011134\U00011173\U00011180\U00011181\U000111b6-\U000111be\U000111c9-\U000111cc\U000111cf\U0001122f-\U00011231\U00011234\U00011236\U00011237\U0001123e\U00011241\U000112df\U000112e3-\U000112ea\U00011300\U00011301\U0001133b\U0001133c\U00011340\U00011366-\U0001136c\U00011370-\U00011374\U000113bb-\U000113c0\U000113ce\U000113d0\U000113d2\U000113e1\U000113e2\U00011438-\U0001143f\U00011442-\U00011444\U00011446\U0001145e\U000114b3-\U000114b8\U000114ba\U000114bf\U000114c0\U000114c2\U000114c3\U000115b2-\U000115b5\U000115bc\U000115bd\U000115bf\U000115c0\U000115dc\U000115dd\U00011633-\U0001163a\U0001163d\U0001163f\U00011640\U000116ab\U000116ad\U000116b0-\U000116b5\U000116b7\U0001171d\U0001171f\U00011722-\U00011725\U00011727-\U0001172b\U0001182f-\U00011837\U00011839\U0001183a\U0001193b\U0001193c\U0001193e\U00011943\U000119d4-\U000119d7\U000119da\U000119db\U000119e0\U00011a01-\U00011a0a\U00011a33-\U00011a38\U00011a3b-\U00011a3e\U00011a47\U00011a51-\U00011a56\U00011a59-\U00011a5b\U00011a8a-\U00011a96\U00011a98\U00011a99\U00011b60\U00011b62-\U00011b64\U00011b66\U00011c30-\U00011c36\U00011c38-\U00011c3d\U00011c3f\U00011c92-\U00011ca7\U00011caa-\U00011cb0\U00011cb2\U00011cb3\U00011cb5\U00011cb6\U00011d31-\U00011d36\U00011d3a\U00011d3c\U00011d3d\U00011d3f-\U00011d45\U00011d47\U00011d90\U00011d91\U00011d95\U00011d97\U00011ef3\U00011ef4\U00011f00\U00011f01\U00011f36-\U00011f3a\U00011f40\U00011f42\U00011f5a\U00013440\U00013447-\U00013455\U0001611e-\U00016129\U0001612d-\U0001612f\U00016af0-\U00016af4\U00016b30-\U00016b36\U00016f4f\U00016f8f-\U00016f92\U00016fe4\U0001bc9d\U0001bc9e\U0001cf00-\U0001cf2d\U0001cf30-\U0001cf46\U0001d167-\U0001d169\U0001d17b-\U0001d182\U0001d185-\U0001d18b\U0001d1aa-\U0001d1ad\U0001d242-\U0001d244\U0001da00-\U0001da36\U0001da3b-\U0001da6c\U0001da75\U0001da84\U0001da9b-\U0001da9f\U0001daa1-\U0001daaf\U0001e000-\U0001e006\U0001e008-\U0001e018\U0001e01b-\U0001e021\U0001e023\U0001e024\U0001e026-\U0001e02a\U0001e08f\U0001e130-\U0001e136\U0001e2ae\U0001e2ec-\U0001e2ef\U0001e4ec-\U0001e4ef\U0001e5ee\U0001e5ef\U0001e6e3\U0001e6e6\U0001e6ee\U0001e6ef\U0001e6f5\U0001e8d0-\U0001e8d6\U0001e944-\U0001e94a\U000e0100-\U000e01ef]+', E'\x5c1', 'g')), E'\u0308(\x3f=[\u0300-\u036f\u0483-\u0487\u0591-\u05bd\u05bf\u05c1\u05c2\u05c4\u05c5\u05c7\u0610-\u061a\u064b-\u065f\u0670\u06d6-\u06dc\u06df-\u06e4\u06e7\u06e8\u06ea-\u06ed\u0711\u0730-\u074a\u07a6-\u07b0\u07eb-\u07f3\u07fd\u0816-\u0819\u081b-\u0823\u0825-\u0827\u0829-\u082d\u0859-\u085b\u0897-\u089f\u08ca-\u08e1\u08e3-\u0902\u093a\u093c\u0941-\u0948\u094d\u0951-\u0957\u0962\u0963\u0981\u09bc\u09c1-\u09c4\u09cd\u09e2\u09e3\u09fe\u0a01\u0a02\u0a3c\u0a41\u0a42\u0a47\u0a48\u0a4b-\u0a4d\u0a51\u0a70\u0a71\u0a75\u0a81\u0a82\u0abc\u0ac1-\u0ac5\u0ac7\u0ac8\u0acd\u0ae2\u0ae3\u0afa-\u0aff\u0b01\u0b3c\u0b3f\u0b41-\u0b44\u0b4d\u0b55\u0b56\u0b62\u0b63\u0b82\u0bc0\u0bcd\u0c00\u0c04\u0c3c\u0c3e-\u0c40\u0c46-\u0c48\u0c4a-\u0c4d\u0c55\u0c56\u0c62\u0c63\u0c81\u0cbc\u0cbf\u0cc6\u0ccc\u0ccd\u0ce2\u0ce3\u0d00\u0d01\u0d3b\u0d3c\u0d41-\u0d44\u0d4d\u0d62\u0d63\u0d81\u0dca\u0dd2-\u0dd4\u0dd6\u0e31\u0e34-\u0e3a\u0e47-\u0e4e\u0eb1\u0eb4-\u0ebc\u0ec8-\u0ece\u0f18\u0f19\u0f35\u0f37\u0f39\u0f71-\u0f7e\u0f80-\u0f84\u0f86\u0f87\u0f8d-\u0f97\u0f99-\u0fbc\u0fc6\u102d-\u1030\u1032-\u1037\u1039\u103a\u103d\u103e\u1058\u1059\u105e-\u1060\u1071-\u1074\u1082\u1085\u1086\u108d\u109d\u135d-\u135f\u1712-\u1714\u1732\u1733\u1752\u1753\u1772\u1773\u17b4\u17b5\u17b7-\u17bd\u17c6\u17c9-\u17d3\u17dd\u180b-\u180d\u180f\u1885\u1886\u18a9\u1920-\u1922\u1927\u1928\u1932\u1939-\u193b\u1a17\u1a18\u1a1b\u1a56\u1a58-\u1a5e\u1a60\u1a62\u1a65-\u1a6c\u1a73-\u1a7c\u1a7f\u1ab0-\u1abd\u1abf-\u1add\u1ae0-\u1aeb\u1b00-\u1b03\u1b34\u1b36-\u1b3a\u1b3c\u1b42\u1b6b-\u1b73\u1b80\u1b81\u1ba2-\u1ba5\u1ba8\u1ba9\u1bab-\u1bad\u1be6\u1be8\u1be9\u1bed\u1bef-\u1bf1\u1c2c-\u1c33\u1c36\u1c37\u1cd0-\u1cd2\u1cd4-\u1ce0\u1ce2-\u1ce8\u1ced\u1cf4\u1cf8\u1cf9\u1dc0-\u1dff\u20d0-\u20dc\u20e1\u20e5-\u20f0\u2cef-\u2cf1\u2d7f\u2de0-\u2dff\u302a-\u302d\u3099\u309a\ua66f\ua674-\ua67d\ua69e\ua69f\ua6f0\ua6f1\ua802\ua806\ua80b\ua825\ua826\ua82c\ua8c4\ua8c5\ua8e0-\ua8f1\ua8ff\ua926-\ua92d\ua947-\ua951\ua980-\ua982\ua9b3\ua9b6-\ua9b9\ua9bc\ua9bd\ua9e5\uaa29-\uaa2e\uaa31\uaa32\uaa35\uaa36\uaa43\uaa4c\uaa7c\uaab0\uaab2-\uaab4\uaab7\uaab8\uaabe\uaabf\uaac1\uaaec\uaaed\uaaf6\uabe5\uabe8\uabed\ufb1e\ufe00-\ufe0f\ufe20-\ufe2f\U000101fd\U000102e0\U00010376-\U0001037a\U00010a01-\U00010a03\U00010a05\U00010a06\U00010a0c-\U00010a0f\U00010a38-\U00010a3a\U00010a3f\U00010ae5\U00010ae6\U00010d24-\U00010d27\U00010d69-\U00010d6d\U00010eab\U00010eac\U00010efa-\U00010eff\U00010f46-\U00010f50\U00010f82-\U00010f85\U00011001\U00011038-\U00011046\U00011070\U00011073\U00011074\U0001107f-\U00011081\U000110b3-\U000110b6\U000110b9\U000110ba\U000110c2\U00011100-\U00011102\U00011127-\U0001112b\U0001112d-\U00011134\U00011173\U00011180\U00011181\U000111b6-\U000111be\U000111c9-\U000111cc\U000111cf\U0001122f-\U00011231\U00011234\U00011236\U00011237\U0001123e\U00011241\U000112df\U000112e3-\U000112ea\U00011300\U00011301\U0001133b\U0001133c\U00011340\U00011366-\U0001136c\U00011370-\U00011374\U000113bb-\U000113c0\U000113ce\U000113d0\U000113d2\U000113e1\U000113e2\U00011438-\U0001143f\U00011442-\U00011444\U00011446\U0001145e\U000114b3-\U000114b8\U000114ba\U000114bf\U000114c0\U000114c2\U000114c3\U000115b2-\U000115b5\U000115bc\U000115bd\U000115bf\U000115c0\U000115dc\U000115dd\U00011633-\U0001163a\U0001163d\U0001163f\U00011640\U000116ab\U000116ad\U000116b0-\U000116b5\U000116b7\U0001171d\U0001171f\U00011722-\U00011725\U00011727-\U0001172b\U0001182f-\U00011837\U00011839\U0001183a\U0001193b\U0001193c\U0001193e\U00011943\U000119d4-\U000119d7\U000119da\U000119db\U000119e0\U00011a01-\U00011a0a\U00011a33-\U00011a38\U00011a3b-\U00011a3e\U00011a47\U00011a51-\U00011a56\U00011a59-\U00011a5b\U00011a8a-\U00011a96\U00011a98\U00011a99\U00011b60\U00011b62-\U00011b64\U00011b66\U00011c30-\U00011c36\U00011c38-\U00011c3d\U00011c3f\U00011c92-\U00011ca7\U00011caa-\U00011cb0\U00011cb2\U00011cb3\U00011cb5\U00011cb6\U00011d31-\U00011d36\U00011d3a\U00011d3c\U00011d3d\U00011d3f-\U00011d45\U00011d47\U00011d90\U00011d91\U00011d95\U00011d97\U00011ef3\U00011ef4\U00011f00\U00011f01\U00011f36-\U00011f3a\U00011f40\U00011f42\U00011f5a\U00013440\U00013447-\U00013455\U0001611e-\U00016129\U0001612d-\U0001612f\U00016af0-\U00016af4\U00016b30-\U00016b36\U00016f4f\U00016f8f-\U00016f92\U00016fe4\U0001bc9d\U0001bc9e\U0001cf00-\U0001cf2d\U0001cf30-\U0001cf46\U0001d167-\U0001d169\U0001d17b-\U0001d182\U0001d185-\U0001d18b\U0001d1aa-\U0001d1ad\U0001d242-\U0001d244\U0001da00-\U0001da36\U0001da3b-\U0001da6c\U0001da75\U0001da84\U0001da9b-\U0001da9f\U0001daa1-\U0001daaf\U0001e000-\U0001e006\U0001e008-\U0001e018\U0001e01b-\U0001e021\U0001e023\U0001e024\U0001e026-\U0001e02a\U0001e08f\U0001e130-\U0001e136\U0001e2ae\U0001e2ec-\U0001e2ef\U0001e4ec-\U0001e4ef\U0001e5ee\U0001e5ef\U0001e6e3\U0001e6e6\U0001e6ee\U0001e6ef\U0001e6f5\U0001e8d0-\U0001e8d6\U0001e944-\U0001e94a\U000e0100-\U000e01ef]*[\u0435\u0415])', '', 'g'))), CASE WHEN value COLLATE "und-x-icu" !~ E'[\u13a0-\u13f5\u13f8-\u13fd\u1c80-\u1c89\ua7cb\ua7cc\ua7ce\ua7d2\ua7d4\ua7da\ua7dc\uab70-\uabbf\uff10-\uff19\uff21-\uff3a\uff41-\uff5a\U00010d50-\U00010d65\U00016ea0-\U00016eb8]' THEN E'\u00b5\u00f8\u0111\u0142\u017f\u0345\u03c2\u03d0\u03d1\u03d5\u03d6\u03f0\u03f1\u03f5' WHEN value COLLATE "und-x-icu" !~ E'[\u13a0-\u13f5\u13f8-\u13fd\u1c80-\u1c89\ua7cb\ua7cc\ua7ce\ua7d2\ua7d4\ua7da\ua7dc\uab70-\uabbf\U00010d50-\U00010d65\U00016ea0-\U00016eb8]' THEN E'\u00b5\u00f8\u0111\u0142\u017f\u0345\u03c2\u03d0\u03d1\u03d5\u03d6\u03f0\u03f1\u03f5\uff10\uff11\uff12\uff13\uff14\uff15\uff16\uff17\uff18\uff19\uff41\uff42\uff43\uff44\uff45\uff46\uff47\uff48\uff49\uff4a\uff4b\uff4c\uff4d\uff4e\uff4f\uff50\uff51\uff52\uff53\uff54\uff55\uff56\uff57\uff58\uff59\uff5a' ELSE E'\u00b5\u00f8\u0111\u0142\u017f\u0345\u03c2\u03d0\u03d1\u03d5\u03d6\u03f0\u03f1\u03f5\uff10\uff11\uff12\uff13\uff14\uff15\uff16\uff17\uff18\uff19\uff41\uff42\uff43\uff44\uff45\uff46\uff47\uff48\uff49\uff4a\uff4b\uff4c\uff4d\uff4e\uff4f\uff50\uff51\uff52\uff53\uff54\uff55\uff56\uff57\uff58\uff59\uff5a\u13f8\u13f9\u13fa\u13fb\u13fc\u13fd\u1c80\u1c81\u1c82\u1c83\u1c84\u1c85\u1c86\u1c87\u1c88\u1c89\ua7cb\ua7cc\ua7ce\ua7d2\ua7d4\ua7da\ua7dc\uab70\uab71\uab72\uab73\uab74\uab75\uab76\uab77\uab78\uab79\uab7a\uab7b\uab7c\uab7d\uab7e\uab7f\uab80\uab81\uab82\uab83\uab84\uab85\uab86\uab87\uab88\uab89\uab8a\uab8b\uab8c\uab8d\uab8e\uab8f\uab90\uab91\uab92\uab93\uab94\uab95\uab96\uab97\uab98\uab99\uab9a\uab9b\uab9c\uab9d\uab9e\uab9f\uaba0\uaba1\uaba2\uaba3\uaba4\uaba5\uaba6\uaba7\uaba8\uaba9\uabaa\uabab\uabac\uabad\uabae\uabaf\uabb0\uabb1\uabb2\uabb3\uabb4\uabb5\uabb6\uabb7\uabb8\uabb9\uabba\uabbb\uabbc\uabbd\uabbe\uabbf\U00010d50\U00010d51\U00010d52\U00010d53\U00010d54\U00010d55\U00010d56\U00010d57\U00010d58\U00010d59\U00010d5a\U00010d5b\U00010d5c\U00010d5d\U00010d5e\U00010d5f\U00010d60\U00010d61\U00010d62\U00010d63\U00010d64\U00010d65\U00016ea0\U00016ea1\U00016ea2\U00016ea3\U00016ea4\U00016ea5\U00016ea6\U00016ea7\U00016ea8\U00016ea9\U00016eaa\U00016eab\U00016eac\U00016ead\U00016eae\U00016eaf\U00016eb0\U00016eb1\U00016eb2\U00016eb3\U00016eb4\U00016eb5\U00016eb6\U00016eb7\U00016eb8' END, E'\u03bcodls\u03b9\u03c3\u03b2\u03b8\u03c6\u03c0\u03ba\u03c1\u03b50123456789abcdefghijklmnopqrstuvwxyz\u13f0\u13f1\u13f2\u13f3\u13f4\u13f5\u0432\u0434\u043e\u0441\u0442\u0442\u044a\u0463\ua64b\u1c8a\u0264\ua7cd\ua7cf\ua7d3\ua7d5\ua7db\u019b\u13a0\u13a1\u13a2\u13a3\u13a4\u13a5\u13a6\u13a7\u13a8\u13a9\u13aa\u13ab\u13ac\u13ad\u13ae\u13af\u13b0\u13b1\u13b2\u13b3\u13b4\u13b5\u13b6\u13b7\u13b8\u13b9\u13ba\u13bb\u13bc\u13bd\u13be\u13bf\u13c0\u13c1\u13c2\u13c3\u13c4\u13c5\u13c6\u13c7\u13c8\u13c9\u13ca\u13cb\u13cc\u13cd\u13ce\u13cf\u13d0\u13d1\u13d2\u13d3\u13d4\u13d5\u13d6\u13d7\u13d8\u13d9\u13da\u13db\u13dc\u13dd\u13de\u13df\u13e0\u13e1\u13e2\u13e3\u13e4\u13e5\u13e6\u13e7\u13e8\u13e9\u13ea\u13eb\u13ec\u13ed\u13ee\u13ef\U00010d70\U00010d71\U00010d72\U00010d73\U00010d74\U00010d75\U00010d76\U00010d77\U00010d78\U00010d79\U00010d7a\U00010d7b\U00010d7c\U00010d7d\U00010d7e\U00010d7f\U00010d80\U00010d81\U00010d82\U00010d83\U00010d84\U00010d85\U00016ebb\U00016ebc\U00016ebd\U00016ebe\U00016ebf\U00016ec0\U00016ec1\U00016ec2\U00016ec3\U00016ec4\U00016ec5\U00016ec6\U00016ec7\U00016ec8\U00016ec9\U00016eca\U00016ecb\U00016ecc\U00016ecd\U00016ece\U00016ecf\U00016ed0\U00016ed1\U00016ed2\U00016ed3'), E'\u00df', E'ss'), E'\u0149', E'\u02bcn'), E'\u0587', E'\u0565\u0582'), E'\u1e9a', E'a\u02be'), E'\ufb00', E'ff'), E'\ufb01', E'fi'), E'\ufb02', E'fl'), E'\ufb03', E'ffi'), E'\ufb04', E'ffl'), E'\ufb05', E'st'), E'\ufb06', E'st'), E'\ufb13', E'\u0574\u0576'), E'\ufb14', E'\u0574\u0565'), E'\ufb15', E'\u0574\u056b'), E'\ufb16', E'\u057e\u0576'), E'\ufb17', E'\u0574\u056d'), NFC) END COLLATE "default"
  $kata_fold$;
END
$$;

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

CREATE OR REPLACE FUNCTION rebuild_issue_search(p_issue_id BIGINT) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
  INSERT INTO issues_search (issue_id, tsv, title_fold, body_fold)
    SELECT id, kata_search_vector(title || ' ' || coalesce(body, '')), kata_fold(title), kata_fold(coalesce(body, ''))
    FROM issues WHERE id = p_issue_id
    ON CONFLICT (issue_id) DO UPDATE
      SET tsv = EXCLUDED.tsv, title_fold = EXCLUDED.title_fold, body_fold = EXCLUDED.body_fold;
END $$;

CREATE OR REPLACE FUNCTION issues_search_trigger_on_issue() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  PERFORM rebuild_issue_search(NEW.id);
  RETURN NULL;
END $$;

CREATE TRIGGER issues_search_after_issue_insert
  AFTER INSERT ON issues
  FOR EACH ROW EXECUTE FUNCTION issues_search_trigger_on_issue();
CREATE TRIGGER issues_search_after_issue_update
  AFTER UPDATE OF title, body ON issues
  FOR EACH ROW EXECUTE FUNCTION issues_search_trigger_on_issue();

-- Stored so a search doesn't rebuild the vector of every matching comment.
ALTER TABLE comments ADD COLUMN tsv tsvector GENERATED ALWAYS AS (kata_search_vector(body)) STORED;
CREATE INDEX idx_comments_search ON comments USING GIN (tsv);
ALTER TABLE comments ADD COLUMN body_fold TEXT GENERATED ALWAYS AS (kata_fold(body)) STORED;

-- Pad complete messages so trimming the cut word preserves the last whole word.
CREATE INDEX idx_events_close_message_search ON events
  USING GIN (kata_search_vector(regexp_replace(left((payload::jsonb ->> 'message') || ' ', 100001), '[^[:space:][:punct:]]*$', '')))
  WHERE type = 'issue.closed' AND jsonb_typeof(payload::jsonb -> 'message') = 'string';

-- ----------------------------------------------------------------------
-- import_mappings: cross-source ID map, last (no FK targets above it).
-- ----------------------------------------------------------------------
CREATE TABLE import_mappings (
  id                BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  source            TEXT NOT NULL,
  external_id       TEXT NOT NULL,
  object_type       TEXT NOT NULL CHECK(object_type IN ('issue','comment','label','link')),
  project_id        BIGINT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  issue_id          BIGINT REFERENCES issues(id) ON DELETE CASCADE,
  comment_id        BIGINT REFERENCES comments(id) ON DELETE CASCADE,
  link_id           BIGINT REFERENCES links(id) ON DELETE CASCADE,
  label             TEXT,
  source_updated_at TEXT,
  imported_at       TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
  observed_status    TEXT,
  observed_status_at TEXT,
  pending_event_uid  TEXT,
  remote_locator     TEXT,
  source_snapshot       TEXT,
  UNIQUE(source, external_id, object_type, project_id),
  CHECK (length(trim(source)) > 0),
  CHECK (length(trim(external_id)) > 0),
  CHECK (object_type != 'issue' OR issue_id IS NOT NULL),
  CHECK (object_type != 'comment' OR (issue_id IS NOT NULL AND comment_id IS NOT NULL)),
  CHECK (object_type != 'label' OR (issue_id IS NOT NULL AND label IS NOT NULL)),
  CHECK (object_type != 'link' OR (issue_id IS NOT NULL AND link_id IS NOT NULL))
);
CREATE INDEX idx_import_mappings_issue ON import_mappings(issue_id);
CREATE INDEX idx_import_mappings_comment ON import_mappings(comment_id);
CREATE INDEX idx_import_mappings_link ON import_mappings(link_id);

CREATE TABLE federation_reset_import_mappings (
  project_id         BIGINT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  owner_project_id   BIGINT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  source             TEXT NOT NULL,
  external_id        TEXT NOT NULL,
  object_type        TEXT NOT NULL,
  issue_uid          TEXT NOT NULL,
  comment_uid        TEXT,
  link_from_uid      TEXT,
  link_to_uid        TEXT,
  link_type          TEXT,
  label              TEXT,
  source_updated_at  TEXT,
  imported_at        TEXT NOT NULL,
  observed_status    TEXT,
  observed_status_at TEXT,
  pending_event_uid  TEXT,
  remote_locator     TEXT,
  source_snapshot    TEXT,
  PRIMARY KEY (project_id, owner_project_id, source, external_id, object_type)
);
CREATE INDEX idx_federation_reset_import_mappings_owner ON federation_reset_import_mappings(owner_project_id);

CREATE TABLE external_root_bindings (
  id                       BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  uid                      TEXT NOT NULL UNIQUE,
  project_id               BIGINT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  issue_id                 BIGINT NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
  root_mapping_id          BIGINT NOT NULL REFERENCES import_mappings(id) ON DELETE CASCADE,
  connector_instance       TEXT NOT NULL,
  external_root_key        TEXT NOT NULL,
  external_account_key     TEXT NOT NULL,
  active                   INTEGER NOT NULL DEFAULT 1 CHECK(active IN (0,1)),
  enabled                  INTEGER NOT NULL DEFAULT 1 CHECK(enabled IN (0,1)),
  paused_reason            TEXT NOT NULL DEFAULT '',
  receive_comments         INTEGER NOT NULL DEFAULT 1 CHECK(receive_comments IN (0,1)),
  receive_comments_after   TEXT,
  publish_comments         INTEGER NOT NULL DEFAULT 0 CHECK(publish_comments IN (0,1)),
  publish_comments_after   TEXT,
  complete_external        INTEGER NOT NULL DEFAULT 1 CHECK(complete_external IN (0,1)),
  claim_token              TEXT NOT NULL DEFAULT '',
  claim_started_at         TEXT,
  last_external_state      TEXT NOT NULL DEFAULT '',
  last_external_revision   TEXT NOT NULL DEFAULT '',
  pending_comment_uid      TEXT NOT NULL DEFAULT '',
  pending_comment_started_at TEXT,
  last_attempt_at          TEXT,
  last_success_at          TEXT,
  last_error_at            TEXT,
  last_error               TEXT NOT NULL DEFAULT '',
  consecutive_failures     INTEGER NOT NULL DEFAULT 0 CHECK(consecutive_failures >= 0),
  next_attempt_at          TEXT,
  created_at               TEXT NOT NULL,
  updated_at               TEXT NOT NULL,
  unbound_at               TEXT,
  CHECK(length(trim(connector_instance)) > 0),
  CHECK(length(trim(external_root_key)) > 0),
  CHECK(length(trim(external_account_key)) > 0)
);
CREATE UNIQUE INDEX idx_external_root_bindings_active_issue
  ON external_root_bindings(issue_id) WHERE active = 1;
CREATE UNIQUE INDEX idx_external_root_bindings_active_root
  ON external_root_bindings(connector_instance, external_root_key) WHERE active = 1;
CREATE INDEX idx_external_root_bindings_due
  ON external_root_bindings(active, enabled, last_attempt_at);

CREATE TABLE external_field_mappings (
  id                 BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  connector_instance TEXT NOT NULL,
  kata_field          TEXT NOT NULL CHECK(kata_field IN ('scheduled_on','deadline_on')),
  external_field_id   TEXT NOT NULL,
  external_field_name TEXT NOT NULL,
  accepted_kinds_json TEXT NOT NULL CHECK(accepted_kinds_json IS JSON),
  nullable            INTEGER NOT NULL CHECK(nullable IN (0,1)),
  writable            INTEGER NOT NULL CHECK(writable IN (0,1)),
  schema_revision     TEXT NOT NULL,
  active              INTEGER NOT NULL DEFAULT 1 CHECK(active IN (0,1)),
  created_at          TEXT NOT NULL,
  updated_at          TEXT NOT NULL
);
CREATE UNIQUE INDEX idx_external_field_mappings_active
  ON external_field_mappings(connector_instance, kata_field) WHERE active = 1;

CREATE TABLE external_field_states (
  binding_id        BIGINT NOT NULL REFERENCES external_root_bindings(id) ON DELETE CASCADE,
  mapping_id        BIGINT NOT NULL REFERENCES external_field_mappings(id),
  baseline_json     TEXT CHECK(baseline_json IS NULL OR baseline_json IS JSON),
  conflicted        INTEGER NOT NULL DEFAULT 0 CHECK(conflicted IN (0,1)),
  conflict_kata     TEXT CHECK(conflict_kata IS NULL OR conflict_kata IS JSON),
  conflict_external TEXT CHECK(conflict_external IS NULL OR conflict_external IS JSON),
  conflict_at       TEXT,
  updated_at        TEXT NOT NULL,
  PRIMARY KEY(binding_id, mapping_id)
);

-- Dormant native cron definitions and attributed run history.
CREATE TABLE cron_jobs (
  id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  uid TEXT NOT NULL UNIQUE CHECK (uid ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
  project_id BIGINT NOT NULL REFERENCES projects(id) ON DELETE RESTRICT,
  name TEXT NOT NULL CHECK (length(trim(name)) BETWEEN 1 AND 256),
  definition_json TEXT NOT NULL CHECK (COALESCE((octet_length(definition_json) <= 262144 AND jsonb_typeof(definition_json::jsonb) = 'object' AND (definition_json::jsonb -> 'version')::text = '1'), FALSE)),
  definition_event_uid TEXT NOT NULL CHECK (definition_event_uid ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
  definition_hlc_json TEXT NOT NULL CHECK (COALESCE((octet_length(definition_hlc_json) <= 16384 AND jsonb_typeof(definition_hlc_json::jsonb) = 'object' AND (definition_hlc_json::jsonb -> 'version')::text = '1' AND ((definition_hlc_json::jsonb->'physical_ms')::text ~ '^[0-9]+$') AND ((definition_hlc_json::jsonb->'counter')::text ~ '^[0-9]+$') AND (definition_hlc_json::jsonb->>'physical_ms')::bigint >= 0 AND (definition_hlc_json::jsonb->>'counter')::bigint >= 0), FALSE)),
  author TEXT NOT NULL CHECK (length(trim(author)) > 0),
  revision BIGINT NOT NULL DEFAULT 1 CHECK (revision >= 1),
  created_at TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
  updated_at TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
  deleted_at TEXT
);
CREATE INDEX idx_cron_jobs_project_name ON cron_jobs(project_id,name) WHERE deleted_at IS NULL;

CREATE TABLE cron_workflows (
  id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  uid TEXT NOT NULL UNIQUE CHECK (uid ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
  project_id BIGINT NOT NULL REFERENCES projects(id) ON DELETE RESTRICT,
  name TEXT NOT NULL CHECK (length(trim(name)) BETWEEN 1 AND 256),
  definition_json TEXT NOT NULL CHECK (COALESCE((octet_length(definition_json) <= 262144 AND jsonb_typeof(definition_json::jsonb) = 'object' AND (definition_json::jsonb -> 'version')::text = '1'), FALSE)),
  definition_event_uid TEXT NOT NULL CHECK (definition_event_uid ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
  definition_hlc_json TEXT NOT NULL CHECK (COALESCE((octet_length(definition_hlc_json) <= 16384 AND jsonb_typeof(definition_hlc_json::jsonb) = 'object' AND (definition_hlc_json::jsonb -> 'version')::text = '1' AND ((definition_hlc_json::jsonb->'physical_ms')::text ~ '^[0-9]+$') AND ((definition_hlc_json::jsonb->'counter')::text ~ '^[0-9]+$') AND (definition_hlc_json::jsonb->>'physical_ms')::bigint >= 0 AND (definition_hlc_json::jsonb->>'counter')::bigint >= 0), FALSE)),
  author TEXT NOT NULL CHECK (length(trim(author)) > 0),
  revision BIGINT NOT NULL DEFAULT 1 CHECK (revision >= 1),
  created_at TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
  updated_at TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
  deleted_at TEXT
);
CREATE INDEX idx_cron_workflows_project_name ON cron_workflows(project_id,name) WHERE deleted_at IS NULL;

CREATE TABLE cron_runs (
  id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  uid TEXT NOT NULL UNIQUE CHECK (uid ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
  project_id BIGINT NOT NULL REFERENCES projects(id) ON DELETE RESTRICT,
  job_uid TEXT CHECK (job_uid IS NULL OR (job_uid ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$')),
  definition_event_uid TEXT CHECK (definition_event_uid IS NULL OR (definition_event_uid ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$')),
  workflow_uid TEXT CHECK (workflow_uid IS NULL OR (workflow_uid ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$')),
  workflow_definition_event_uid TEXT CHECK (workflow_definition_event_uid IS NULL OR (workflow_definition_event_uid ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$')),
  occurrence_key TEXT CHECK (occurrence_key IS NULL OR length(occurrence_key) BETWEEN 1 AND 1024),
  issue_uid TEXT CHECK (issue_uid IS NULL OR (issue_uid ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$')),
  actor TEXT NOT NULL CHECK (length(trim(actor)) > 0 AND octet_length(actor) <= 256),
  teammate TEXT CHECK (teammate IS NULL OR (length(trim(teammate)) > 0 AND octet_length(teammate) <= 256)),
  executor_label TEXT CHECK (executor_label IS NULL OR (length(trim(executor_label)) > 0 AND octet_length(executor_label) <= 256)),
  status TEXT NOT NULL,
  summary_json TEXT NOT NULL DEFAULT '{"version":1}' CHECK (COALESCE((octet_length(summary_json) <= 65536 AND jsonb_typeof(summary_json::jsonb) = 'object' AND (summary_json::jsonb -> 'version')::text = '1' AND (summary_json::jsonb->'input_tokens' IS NULL OR ((summary_json::jsonb->'input_tokens')::text ~ '^[0-9]+$')) AND (summary_json::jsonb->'output_tokens' IS NULL OR ((summary_json::jsonb->'output_tokens')::text ~ '^[0-9]+$'))), FALSE)),
  revision BIGINT NOT NULL DEFAULT 1 CHECK (revision >= 1),
  created_at TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"000Z"') CHECK (created_at ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{9}Z$'),
  started_at TEXT,
  ended_at TEXT,
  updated_at TEXT NOT NULL DEFAULT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
  CHECK ((job_uid IS NULL) = (definition_event_uid IS NULL)),
  CHECK ((workflow_uid IS NULL) = (workflow_definition_event_uid IS NULL)),
  CHECK (job_uid IS NOT NULL OR workflow_uid IS NOT NULL)
);
CREATE INDEX idx_cron_runs_project_time ON cron_runs(project_id,created_at,uid);
CREATE INDEX idx_cron_runs_job_time ON cron_runs(project_id,job_uid,created_at,uid);
CREATE INDEX idx_cron_runs_project_skipped ON cron_runs(project_id) WHERE status='skipped';
CREATE INDEX idx_events_project_cron ON events(project_id) WHERE type LIKE 'cron.%';
CREATE INDEX idx_events_cron_summary_v2 ON events(project_id) WHERE type IN ('cron.run.observed','cron.run.snapshot') AND ((payload::jsonb)->'summary'->'reason' IS NOT NULL OR (payload::jsonb)->'summary'->'trigger' IS NOT NULL OR (payload::jsonb)->'summary'->'usage' IS NOT NULL OR (payload::jsonb)->'summary'->'steps' IS NOT NULL OR (payload::jsonb)->'summary'->'log_ref' IS NOT NULL);
CREATE INDEX idx_cron_runs_summary_v2 ON cron_runs(project_id) WHERE ((summary_json::jsonb)->'reason' IS NOT NULL OR (summary_json::jsonb)->'trigger' IS NOT NULL OR (summary_json::jsonb)->'usage' IS NOT NULL OR (summary_json::jsonb)->'steps' IS NOT NULL OR (summary_json::jsonb)->'log_ref' IS NOT NULL);
CREATE INDEX idx_events_cron_run_uid ON events(project_id, type, (payload::jsonb->>'uid')) WHERE type LIKE 'cron.%';

-- Teams are daemon-local actor groups; restricted empty policies stay restricted.
CREATE TABLE teams (
 uid TEXT PRIMARY KEY,
 name TEXT NOT NULL UNIQUE,
 revision BIGINT NOT NULL DEFAULT 1
);
CREATE TABLE team_memberships (
 team_uid TEXT NOT NULL REFERENCES teams(uid) ON DELETE CASCADE,
 actor TEXT NOT NULL,
 PRIMARY KEY(team_uid,actor)
);
CREATE INDEX idx_team_memberships_actor ON team_memberships(actor,team_uid);
CREATE TABLE project_access_policies (
 project_uid TEXT PRIMARY KEY REFERENCES projects(uid) ON DELETE CASCADE,
 visibility TEXT NOT NULL,
 revision BIGINT NOT NULL DEFAULT 1
);
CREATE TABLE project_access_teams (
 project_uid TEXT NOT NULL REFERENCES project_access_policies(project_uid) ON DELETE CASCADE,
 team_uid TEXT NOT NULL REFERENCES teams(uid) ON DELETE CASCADE,
 PRIMARY KEY(project_uid,team_uid)
);
CREATE INDEX idx_project_access_teams_team ON project_access_teams(team_uid,project_uid);
CREATE TABLE cron_access_policies (
 project_uid TEXT PRIMARY KEY REFERENCES projects(uid) ON DELETE CASCADE,
 define_mode TEXT NOT NULL,
 observe_mode TEXT NOT NULL,
 revision BIGINT NOT NULL DEFAULT 1
);
CREATE TABLE cron_access_teams (
 project_uid TEXT NOT NULL REFERENCES cron_access_policies(project_uid) ON DELETE CASCADE,
 grant_kind TEXT NOT NULL,
 team_uid TEXT NOT NULL REFERENCES teams(uid) ON DELETE CASCADE,
 PRIMARY KEY(project_uid,grant_kind,team_uid)
);
CREATE INDEX idx_cron_access_teams_team ON cron_access_teams(team_uid,project_uid,grant_kind);
INSERT INTO meta(key,value) VALUES('project_access_revision','1');

-- Root public-key pins and proofs are portable. Private signing material is not.
CREATE TABLE federation_root_keys (
 project_uid TEXT NOT NULL REFERENCES projects(uid) ON DELETE CASCADE,
 authority_uid TEXT NOT NULL,
 key_id TEXT NOT NULL,
 public_key TEXT NOT NULL,
 active SMALLINT NOT NULL DEFAULT 1,
 PRIMARY KEY(project_uid,key_id)
);
CREATE UNIQUE INDEX uniq_federation_root_active ON federation_root_keys(project_uid) WHERE active=1;
CREATE TABLE federation_event_provenance (
 project_uid TEXT NOT NULL,
 event_uid TEXT NOT NULL,
 content_hash TEXT NOT NULL,
 reset_epoch BIGINT NOT NULL,
 sequence BIGINT NOT NULL,
 key_id TEXT NOT NULL,
 receipt TEXT NOT NULL,
 PRIMARY KEY(project_uid,event_uid),
 UNIQUE(project_uid,reset_epoch,sequence),
 FOREIGN KEY(project_uid,key_id) REFERENCES federation_root_keys(project_uid,key_id) ON DELETE CASCADE
);
CREATE TABLE federation_entity_provenance (
 project_uid TEXT NOT NULL,
 kind TEXT NOT NULL,
 entity_uid TEXT NOT NULL,
 event_uid TEXT NOT NULL,
 PRIMARY KEY(project_uid,kind,entity_uid),
 FOREIGN KEY(project_uid,event_uid) REFERENCES federation_event_provenance(project_uid,event_uid) ON DELETE CASCADE
);

-- Per-hop source mappings retain retry identities independently of source history.
CREATE TABLE federation_relay_outbox (
 id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 project_uid TEXT NOT NULL REFERENCES projects(uid) ON DELETE CASCADE,
 binding_uid TEXT NOT NULL,
 stream TEXT NOT NULL,
 reset_epoch BIGINT NOT NULL,
 source_uid TEXT NOT NULL,
 source_hash TEXT NOT NULL,
 envelope TEXT NOT NULL,
 emitted INTEGER NOT NULL DEFAULT 0,
 acknowledged INTEGER NOT NULL DEFAULT 0,
 UNIQUE(binding_uid,stream,reset_epoch,source_uid)
);
CREATE INDEX idx_relay_outbox_pending ON federation_relay_outbox(binding_uid,stream,reset_epoch,id) WHERE acknowledged=0;

-- Offers remain unresolved until complete data is durably committed. Numeric
-- sequence gaps are valid; the recorded offer order defines the accepted prefix.
CREATE TABLE federation_relay_inbox (
 project_uid TEXT NOT NULL REFERENCES projects(uid) ON DELETE CASCADE,
 binding_uid TEXT NOT NULL,
 stream TEXT NOT NULL,
 reset_epoch BIGINT NOT NULL,
 sequence BIGINT NOT NULL,
 source_uid TEXT NOT NULL,
 source_hash TEXT NOT NULL,
 envelope_digest TEXT NOT NULL,
 envelope TEXT NOT NULL,
 accepted INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(binding_uid,stream,reset_epoch,sequence),
 UNIQUE(binding_uid,stream,reset_epoch,source_uid)
);
CREATE INDEX idx_relay_inbox_prefix ON federation_relay_inbox(binding_uid,stream,reset_epoch,sequence) WHERE accepted=0;
CREATE TABLE federation_relay_cursors (
 project_uid TEXT NOT NULL REFERENCES projects(uid) ON DELETE CASCADE,
 binding_uid TEXT NOT NULL,
 stream TEXT NOT NULL,
 reset_epoch BIGINT NOT NULL,
 offered_through BIGINT NOT NULL DEFAULT 0,
 accepted_through BIGINT NOT NULL DEFAULT 0,
 emitted_through BIGINT NOT NULL DEFAULT 0,
 acknowledged_through BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(binding_uid,stream,reset_epoch)
);

-- Portable original float32 artifacts are separate from the local vector index.
-- Non-null staging_expires_at never establishes durable relay acceptance.
CREATE TABLE federation_embedding_artifacts (
  project_uid TEXT NOT NULL REFERENCES projects(uid) ON DELETE CASCADE,
  digest TEXT NOT NULL,
  issue_uid TEXT NOT NULL,
  input_hash TEXT NOT NULL,
  recipe_fingerprint TEXT NOT NULL,
  vector_byte_size BIGINT NOT NULL,
  manifest TEXT NOT NULL,
  artifact TEXT NOT NULL,
  staging_expires_at TEXT,
  PRIMARY KEY(project_uid,digest)
);
CREATE INDEX idx_embedding_artifacts_input ON federation_embedding_artifacts(project_uid,issue_uid,input_hash,recipe_fingerprint);
CREATE INDEX idx_embedding_artifacts_staging ON federation_embedding_artifacts(project_uid,staging_expires_at) WHERE staging_expires_at IS NOT NULL;

-- Daemon-owned MCP Events subscriptions. Callback delivery state, retry state
-- and cursors live in one row per subscription. Validation is in Go.
CREATE TABLE mcp_event_subscriptions (
  id TEXT PRIMARY KEY,
  principal_authority TEXT NOT NULL,
  principal_subject TEXT NOT NULL,
  principal_key TEXT NOT NULL,
  actor TEXT NOT NULL DEFAULT '',
  event_name TEXT NOT NULL,
  arguments TEXT NOT NULL,
  callback_url TEXT NOT NULL,
  secret_enc BYTEA NOT NULL,
  previous_secret_enc BYTEA,
  previous_secret_until TEXT,
  verified_at TEXT,
  incarnation TEXT NOT NULL,
  generation BIGINT NOT NULL DEFAULT 0,
  state TEXT NOT NULL,
  end_reason TEXT NOT NULL DEFAULT '',
  expires_at TEXT,
  dirty INTEGER NOT NULL DEFAULT 0,
  catalog_version TEXT NOT NULL DEFAULT '',
  pending_kind TEXT,
  pending_message_id TEXT,
  pending_body BYTEA,
  attempt_count INTEGER NOT NULL DEFAULT 0,
  next_attempt_at TEXT,
  claim_token TEXT,
  claim_until TEXT,
  failed_since TEXT,
  failed_attempts INTEGER NOT NULL DEFAULT 0,
  last_delivery_at TEXT,
  last_error TEXT NOT NULL DEFAULT '',
  dead_letter_count INTEGER NOT NULL DEFAULT 0,
  ended_at TEXT,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL
);
CREATE INDEX idx_mcp_event_subscriptions_due ON mcp_event_subscriptions(state, next_attempt_at);
CREATE INDEX idx_mcp_event_subscriptions_principal_callback ON mcp_event_subscriptions(principal_key, callback_url);
CREATE INDEX idx_mcp_event_subscriptions_ended ON mcp_event_subscriptions(state, ended_at);

CREATE INDEX idx_events_next_claim ON events(project_id, left(payload::jsonb ->> 'idempotency_key', 256), id DESC) WHERE type = 'issue.assigned';
