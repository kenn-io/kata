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

-- Custom text-search config: lower-no-stem tokenization. kata_fold has already
-- removed what search ignores. The name is kept from when it applied unaccent.
DROP TEXT SEARCH CONFIGURATION IF EXISTS kata_simple_unaccent;
CREATE TEXT SEARCH CONFIGURATION kata_simple_unaccent (COPY = simple);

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
CREATE INDEX idx_events_issue   ON events(issue_id, id) WHERE issue_id IS NOT NULL;
CREATE INDEX idx_events_related ON events(related_issue_id, id) WHERE related_issue_id IS NOT NULL;
CREATE INDEX idx_events_issue_uid ON events(issue_uid) WHERE issue_uid IS NOT NULL;
CREATE INDEX idx_events_issue_uid_id ON events(issue_uid, id) WHERE issue_uid IS NOT NULL;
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
  ON federation_quarantine(project_id, direction)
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
  folded := normalize(replace(replace(folded, U&'\0435\0308', U&'\0435'), U&'\0415\0308', U&'\0415'), NFC);
  folded := translate(folded,
    'ＡＢＣＤＥＦＧＨＩＪＫＬＭＮＯＰＱＲＳＴＵＶＷＸＹＺａｂｃｄｅｆｇｈｉｊｋｌｍｎｏｐｑｒｓｔｕｖｗｘｙｚ０１２３４５６７８９',
    'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789');
  folded := translate(lower(folded COLLATE pg_catalog.pg_c_utf8), 'øđłςſµϐϑϕϖϰϱϵᲀᲁᲂᲃᲄᲅᲆᲇᲈ', 'odlσsμβθφπκρεвдосттъѣꙋ');
  folded := replace(replace(replace(folded, 'և', 'եւ'), 'ﬓ', 'մն'), 'ﬔ', 'մե');
  folded := replace(replace(replace(folded, 'ﬕ', 'մի'), 'ﬖ', 'վն'), 'ﬗ', 'մխ');
  folded := replace(replace(replace(folded, 'ß', 'ss'), 'ﬀ', 'ff'), 'ﬁ', 'fi');
  folded := replace(replace(replace(folded, 'ﬂ', 'fl'), 'ﬃ', 'ffi'), 'ﬄ', 'ffl');
  RETURN replace(replace(folded, 'ﬅ', 'st'), 'ﬆ', 'st');
END $$;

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
