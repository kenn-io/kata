-- Canonical kata SQLite schema at db.CurrentSchemaVersion(). Older databases
-- reach this shape via JSONL cutover (internal/jsonl/cutover.go); fresh
-- databases start here when sqlitestore.Open bootstraps schema.sql inside a
-- transaction.

CREATE TABLE projects (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  uid        TEXT NOT NULL UNIQUE,
  name       TEXT NOT NULL UNIQUE,
  created_at DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  deleted_at DATETIME,
  metadata   TEXT NOT NULL DEFAULT '{}'
               CHECK (json_valid(metadata) AND json_type(metadata) = 'object'),
  revision   INTEGER NOT NULL DEFAULT 1,
  CHECK (length(uid) = 26),
  CHECK (length(trim(name)) > 0),
  CHECK (name NOT GLOB '*#*')
);
CREATE INDEX idx_projects_active ON projects(id) WHERE deleted_at IS NULL;

CREATE TABLE project_aliases (
  id              INTEGER PRIMARY KEY AUTOINCREMENT,
  project_id      INTEGER NOT NULL REFERENCES projects(id),
  alias_identity  TEXT UNIQUE NOT NULL,    -- normalized git remote, or 'local://<abs path>'
  alias_kind      TEXT NOT NULL CHECK(alias_kind IN ('git','local')),
  created_at      DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  CHECK (length(trim(alias_identity)) > 0)
);
CREATE INDEX idx_project_aliases_project ON project_aliases(project_id);

CREATE TABLE issues (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  uid           TEXT NOT NULL UNIQUE,
  project_id    INTEGER NOT NULL REFERENCES projects(id),
  short_id      TEXT NOT NULL,
  title         TEXT NOT NULL,
  body          TEXT NOT NULL DEFAULT '',
  status        TEXT NOT NULL CHECK(status IN ('open','closed')) DEFAULT 'open',
  closed_reason TEXT CHECK(closed_reason IN ('done','wontfix','duplicate','superseded','audit-no-change')),
  owner         TEXT,
  assignment_expires_on DATETIME
    CONSTRAINT issues_assignment_expiry_requires_owner
      CHECK (assignment_expires_on IS NULL OR owner IS NOT NULL),
  priority      INTEGER,                       -- 0 = highest, 4 = lowest; NULL = unset
  author        TEXT NOT NULL,
  created_at    DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  updated_at    DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  closed_at     DATETIME,
  deleted_at    DATETIME,
  metadata      TEXT NOT NULL DEFAULT '{}'
                  CHECK (json_valid(metadata) AND json_type(metadata) = 'object'),
  revision      INTEGER NOT NULL DEFAULT 1,
  content_revision INTEGER NOT NULL DEFAULT 0,
  recurrence_id   INTEGER REFERENCES recurrences(id) ON DELETE SET NULL,
  occurrence_key  TEXT,
  CHECK (length(uid) = 26),
  CHECK (length(trim(title))  > 0),
  CHECK (length(trim(author)) > 0),
  CHECK (status = 'closed' OR (closed_at IS NULL AND closed_reason IS NULL)),
  CHECK (priority IS NULL OR priority BETWEEN 0 AND 4),
  CHECK (length(short_id) BETWEEN 4 AND 26),
  CHECK (short_id NOT GLOB '*[^0-9abcdefghjkmnpqrstvwxyz]*'),
  CHECK (short_id = lower(substr(uid, 27 - length(short_id), length(short_id))))
);
CREATE INDEX idx_issues_uid_prefix ON issues(uid COLLATE NOCASE, uid);
CREATE INDEX idx_issues_project_uid_prefix ON issues(project_id, uid COLLATE NOCASE, uid);
CREATE INDEX idx_issues_project_status_updated
  ON issues(project_id, status, updated_at DESC) WHERE deleted_at IS NULL;
CREATE INDEX idx_issues_project_updated
  ON issues(project_id, updated_at DESC) WHERE deleted_at IS NULL;
CREATE INDEX idx_issues_project_created
  ON issues(project_id, (strftime('%Y-%m-%dT%H:%M:%S', substr((CASE WHEN max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -')) > 0 THEN replace(substr(replace(created_at, ' +0000 UTC', 'Z'), 1, max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))-1), ' ', 'T') || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+1, 3) || ':' || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+4, 2) ELSE replace(created_at, ' +0000 UTC', 'Z') END),1,19) || (CASE WHEN substr(CASE WHEN max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -')) > 0 THEN replace(substr(replace(created_at, ' +0000 UTC', 'Z'), 1, max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))-1), ' ', 'T') || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+1, 3) || ':' || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+4, 2) ELSE replace(created_at, ' +0000 UTC', 'Z') END,-1)='Z' THEN 'Z' WHEN substr(CASE WHEN max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -')) > 0 THEN replace(substr(replace(created_at, ' +0000 UTC', 'Z'), 1, max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))-1), ' ', 'T') || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+1, 3) || ':' || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+4, 2) ELSE replace(created_at, ' +0000 UTC', 'Z') END,-6,1) IN ('+','-') THEN substr(CASE WHEN max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -')) > 0 THEN replace(substr(replace(created_at, ' +0000 UTC', 'Z'), 1, max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))-1), ' ', 'T') || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+1, 3) || ':' || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+4, 2) ELSE replace(created_at, ' +0000 UTC', 'Z') END,-6) ELSE '' END)) || '.' || CASE WHEN substr((CASE WHEN max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -')) > 0 THEN replace(substr(replace(created_at, ' +0000 UTC', 'Z'), 1, max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))-1), ' ', 'T') || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+1, 3) || ':' || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+4, 2) ELSE replace(created_at, ' +0000 UTC', 'Z') END),20,1)='.' THEN substr(substr((CASE WHEN max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -')) > 0 THEN replace(substr(replace(created_at, ' +0000 UTC', 'Z'), 1, max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))-1), ' ', 'T') || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+1, 3) || ':' || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+4, 2) ELSE replace(created_at, ' +0000 UTC', 'Z') END),21,length((CASE WHEN max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -')) > 0 THEN replace(substr(replace(created_at, ' +0000 UTC', 'Z'), 1, max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))-1), ' ', 'T') || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+1, 3) || ':' || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+4, 2) ELSE replace(created_at, ' +0000 UTC', 'Z') END))-20-length(CASE WHEN substr(CASE WHEN max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -')) > 0 THEN replace(substr(replace(created_at, ' +0000 UTC', 'Z'), 1, max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))-1), ' ', 'T') || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+1, 3) || ':' || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+4, 2) ELSE replace(created_at, ' +0000 UTC', 'Z') END,-1)='Z' THEN 'Z' WHEN substr(CASE WHEN max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -')) > 0 THEN replace(substr(replace(created_at, ' +0000 UTC', 'Z'), 1, max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))-1), ' ', 'T') || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+1, 3) || ':' || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+4, 2) ELSE replace(created_at, ' +0000 UTC', 'Z') END,-6,1) IN ('+','-') THEN substr(CASE WHEN max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -')) > 0 THEN replace(substr(replace(created_at, ' +0000 UTC', 'Z'), 1, max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))-1), ' ', 'T') || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+1, 3) || ':' || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+4, 2) ELSE replace(created_at, ' +0000 UTC', 'Z') END,-6) ELSE '' END)) || '000000000',1,9) ELSE '000000000' END), id) WHERE deleted_at IS NULL;
CREATE INDEX idx_issues_created
  ON issues((strftime('%Y-%m-%dT%H:%M:%S', substr((CASE WHEN max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -')) > 0 THEN replace(substr(replace(created_at, ' +0000 UTC', 'Z'), 1, max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))-1), ' ', 'T') || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+1, 3) || ':' || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+4, 2) ELSE replace(created_at, ' +0000 UTC', 'Z') END),1,19) || (CASE WHEN substr(CASE WHEN max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -')) > 0 THEN replace(substr(replace(created_at, ' +0000 UTC', 'Z'), 1, max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))-1), ' ', 'T') || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+1, 3) || ':' || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+4, 2) ELSE replace(created_at, ' +0000 UTC', 'Z') END,-1)='Z' THEN 'Z' WHEN substr(CASE WHEN max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -')) > 0 THEN replace(substr(replace(created_at, ' +0000 UTC', 'Z'), 1, max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))-1), ' ', 'T') || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+1, 3) || ':' || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+4, 2) ELSE replace(created_at, ' +0000 UTC', 'Z') END,-6,1) IN ('+','-') THEN substr(CASE WHEN max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -')) > 0 THEN replace(substr(replace(created_at, ' +0000 UTC', 'Z'), 1, max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))-1), ' ', 'T') || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+1, 3) || ':' || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+4, 2) ELSE replace(created_at, ' +0000 UTC', 'Z') END,-6) ELSE '' END)) || '.' || CASE WHEN substr((CASE WHEN max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -')) > 0 THEN replace(substr(replace(created_at, ' +0000 UTC', 'Z'), 1, max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))-1), ' ', 'T') || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+1, 3) || ':' || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+4, 2) ELSE replace(created_at, ' +0000 UTC', 'Z') END),20,1)='.' THEN substr(substr((CASE WHEN max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -')) > 0 THEN replace(substr(replace(created_at, ' +0000 UTC', 'Z'), 1, max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))-1), ' ', 'T') || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+1, 3) || ':' || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+4, 2) ELSE replace(created_at, ' +0000 UTC', 'Z') END),21,length((CASE WHEN max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -')) > 0 THEN replace(substr(replace(created_at, ' +0000 UTC', 'Z'), 1, max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))-1), ' ', 'T') || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+1, 3) || ':' || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+4, 2) ELSE replace(created_at, ' +0000 UTC', 'Z') END))-20-length(CASE WHEN substr(CASE WHEN max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -')) > 0 THEN replace(substr(replace(created_at, ' +0000 UTC', 'Z'), 1, max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))-1), ' ', 'T') || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+1, 3) || ':' || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+4, 2) ELSE replace(created_at, ' +0000 UTC', 'Z') END,-1)='Z' THEN 'Z' WHEN substr(CASE WHEN max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -')) > 0 THEN replace(substr(replace(created_at, ' +0000 UTC', 'Z'), 1, max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))-1), ' ', 'T') || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+1, 3) || ':' || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+4, 2) ELSE replace(created_at, ' +0000 UTC', 'Z') END,-6,1) IN ('+','-') THEN substr(CASE WHEN max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -')) > 0 THEN replace(substr(replace(created_at, ' +0000 UTC', 'Z'), 1, max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))-1), ' ', 'T') || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+1, 3) || ':' || substr(replace(created_at, ' +0000 UTC', 'Z'), max(instr(replace(created_at, ' +0000 UTC', 'Z'), ' +'), instr(replace(created_at, ' +0000 UTC', 'Z'), ' -'))+4, 2) ELSE replace(created_at, ' +0000 UTC', 'Z') END,-6) ELSE '' END)) || '000000000',1,9) ELSE '000000000' END), id) WHERE deleted_at IS NULL;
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
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  uid        TEXT NOT NULL UNIQUE,
  issue_id   INTEGER NOT NULL REFERENCES issues(id),
  author     TEXT NOT NULL,
  body       TEXT NOT NULL,
  created_at DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  teammate TEXT,
  reply_to_uid TEXT,
  reply_kind TEXT,
  edited_at DATETIME,
  CHECK (length(uid) = 26),
  CHECK (length(trim(author)) > 0),
  CHECK (length(trim(body))   > 0)
);
CREATE INDEX idx_comments_issue ON comments(issue_id, created_at);

CREATE INDEX idx_comments_reply_to ON comments(reply_to_uid) WHERE reply_to_uid IS NOT NULL;
CREATE INDEX idx_comments_uid_handle ON comments(lower(substr(uid, 21)));

CREATE TABLE links (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  from_issue_id INTEGER NOT NULL REFERENCES issues(id),
  to_issue_id   INTEGER NOT NULL REFERENCES issues(id),
  from_issue_uid TEXT NOT NULL,
  to_issue_uid   TEXT NOT NULL,
  type          TEXT NOT NULL CHECK(type IN ('parent','blocks','related')),
  author        TEXT NOT NULL,
  created_at    DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  UNIQUE(from_issue_id, to_issue_id, type),
  CHECK (from_issue_id <> to_issue_id),
  CHECK (length(from_issue_uid) = 26),
  CHECK (length(to_issue_uid) = 26),
  CHECK (length(trim(author)) > 0),
  CHECK (type <> 'related' OR from_issue_id < to_issue_id)
);
CREATE UNIQUE INDEX uniq_one_parent_per_child
  ON links(from_issue_id) WHERE type = 'parent';
CREATE INDEX idx_links_from    ON links(from_issue_id, type);
CREATE INDEX idx_links_to      ON links(to_issue_id, type);
CREATE INDEX idx_links_from_uid ON links(from_issue_uid);
CREATE INDEX idx_links_to_uid   ON links(to_issue_uid);

CREATE TRIGGER trg_links_uid_consistency_insert
BEFORE INSERT ON links
FOR EACH ROW BEGIN
  SELECT RAISE(ABORT, 'from_issue_uid does not match from_issue_id')
  WHERE NEW.from_issue_uid <> (SELECT uid FROM issues WHERE id = NEW.from_issue_id);
  SELECT RAISE(ABORT, 'to_issue_uid does not match to_issue_id')
  WHERE NEW.to_issue_uid <> (SELECT uid FROM issues WHERE id = NEW.to_issue_id);
END;
CREATE TRIGGER trg_links_uid_consistency_update
BEFORE UPDATE ON links
FOR EACH ROW BEGIN
  SELECT RAISE(ABORT, 'from_issue_uid does not match from_issue_id')
  WHERE NEW.from_issue_uid <> (SELECT uid FROM issues WHERE id = NEW.from_issue_id);
  SELECT RAISE(ABORT, 'to_issue_uid does not match to_issue_id')
  WHERE NEW.to_issue_uid <> (SELECT uid FROM issues WHERE id = NEW.to_issue_id);
END;

CREATE TRIGGER trg_projects_uid_immutable
BEFORE UPDATE OF uid ON projects
FOR EACH ROW BEGIN
  SELECT RAISE(ABORT, 'projects.uid is immutable')
  WHERE NEW.uid <> OLD.uid;
END;
CREATE TRIGGER trg_issues_uid_immutable
BEFORE UPDATE OF uid ON issues
FOR EACH ROW BEGIN
  SELECT RAISE(ABORT, 'issues.uid is immutable')
  WHERE NEW.uid <> OLD.uid;
END;

CREATE TABLE issue_labels (
  issue_id   INTEGER NOT NULL REFERENCES issues(id),
  label      TEXT NOT NULL,
  author     TEXT NOT NULL,
  created_at DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  PRIMARY KEY(issue_id, label),
  CHECK (length(label) BETWEEN 1 AND 64),
  CHECK (label NOT GLOB '*[^a-z0-9._:-]*'),
  CHECK (length(trim(author)) > 0)
);
CREATE INDEX idx_issue_labels_label ON issue_labels(label);

CREATE TABLE recurrences (
  id                     INTEGER PRIMARY KEY,
  uid                    TEXT NOT NULL UNIQUE CHECK (length(uid) = 26),
  project_id             INTEGER NOT NULL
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
                           CHECK (json_valid(template_labels)
                                  AND json_type(template_labels) = 'array'),
  template_metadata      TEXT NOT NULL DEFAULT '{}'
                           CHECK (json_valid(template_metadata)
                                  AND json_type(template_metadata) = 'object'),
  next_occurrence_key    TEXT,
  last_materialized_uid  TEXT,
  author                 TEXT NOT NULL CHECK (length(trim(author)) > 0),
  revision               INTEGER NOT NULL DEFAULT 1,
  created_at             DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
  updated_at             DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
  deleted_at             DATETIME
);

CREATE INDEX recurrences_project ON recurrences(project_id)
  WHERE deleted_at IS NULL;

CREATE TABLE events (
  id                  INTEGER PRIMARY KEY AUTOINCREMENT,
  uid                 TEXT NOT NULL UNIQUE,
  origin_instance_uid TEXT NOT NULL,
  project_id          INTEGER NOT NULL REFERENCES projects(id),
  project_name    TEXT NOT NULL,
  issue_id            INTEGER REFERENCES issues(id),
  issue_uid           TEXT,
  related_issue_id    INTEGER REFERENCES issues(id),
  related_issue_uid   TEXT,
  type                TEXT NOT NULL,
  actor               TEXT NOT NULL,
  payload             TEXT NOT NULL DEFAULT '{}',
  hlc_physical_ms     INTEGER NOT NULL,
  hlc_counter         INTEGER NOT NULL,
  content_hash        TEXT NOT NULL,
  created_at          DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  CHECK (length(trim(actor)) > 0),
  CHECK (json_valid(payload)),
  CHECK (length(uid) = 26),
  CHECK (length(origin_instance_uid) = 26),
  CHECK (hlc_physical_ms > 0),
  CHECK (hlc_counter >= 0),
  CHECK (length(content_hash) = 64)
);
CREATE INDEX idx_events_project ON events(project_id, id);
CREATE INDEX idx_events_project_created ON events(project_id, created_at);
CREATE INDEX idx_events_project_type_id ON events(project_id, type, id);
CREATE INDEX idx_events_project_events ON events(project_id, id) WHERE type LIKE 'project.%';
CREATE INDEX idx_events_link_history ON events(
  project_id, id, uid, origin_instance_uid, issue_uid, related_issue_uid, type, actor,
  hlc_physical_ms, hlc_counter, created_at
) WHERE type IN ('issue.created','issue.linked','issue.links_changed','issue.moved','issue.restored','issue.snapshot','issue.soft_deleted','issue.unlinked','project.author_rewritten');
CREATE TABLE event_link_refs (
  issue_uid TEXT NOT NULL,
  event_id  INTEGER NOT NULL,
  PRIMARY KEY (issue_uid, event_id)
) WITHOUT ROWID;
CREATE INDEX idx_event_link_refs_event ON event_link_refs(event_id);
CREATE TRIGGER events_ai_link_refs AFTER INSERT ON events
WHEN NEW.type IN ('issue.linked','issue.unlinked','issue.links_changed','issue.created','issue.snapshot','issue.moved')
BEGIN
  INSERT OR IGNORE INTO event_link_refs(issue_uid, event_id)
  SELECT uid, NEW.id FROM (
    SELECT NEW.issue_uid AS uid
    UNION ALL SELECT CASE WHEN json_type(NEW.payload, '$.from_uid') = 'text' THEN json_extract(NEW.payload, '$.from_uid') END
    UNION ALL SELECT CASE WHEN json_type(NEW.payload, '$.to_uid') = 'text' THEN json_extract(NEW.payload, '$.to_uid') END
    UNION ALL SELECT CASE WHEN json_type(NEW.payload, '$.link_from_uid') = 'text' THEN json_extract(NEW.payload, '$.link_from_uid') END
    UNION ALL SELECT CASE WHEN json_type(NEW.payload, '$.link_to_uid') = 'text' THEN json_extract(NEW.payload, '$.link_to_uid') END
  ) WHERE NEW.type IN ('issue.linked','issue.unlinked') AND typeof(uid) = 'text' AND uid <> '';

  INSERT OR IGNORE INTO event_link_refs(issue_uid, event_id)
  SELECT uid, NEW.id FROM (
    SELECT NEW.issue_uid AS uid
    UNION ALL SELECT CASE WHEN json_type(NEW.payload, '$.parent_set_uid') = 'text' THEN json_extract(NEW.payload, '$.parent_set_uid') END
    UNION ALL SELECT CASE WHEN json_type(NEW.payload, '$.parent_removed_uid') = 'text' THEN json_extract(NEW.payload, '$.parent_removed_uid') END
    UNION ALL SELECT j.value FROM json_each(CASE WHEN json_type(NEW.payload, '$.blocks_added_uids') = 'array' THEN json_extract(NEW.payload, '$.blocks_added_uids') ELSE '[]' END) AS j WHERE j.type = 'text'
    UNION ALL SELECT j.value FROM json_each(CASE WHEN json_type(NEW.payload, '$.blocks_removed_uids') = 'array' THEN json_extract(NEW.payload, '$.blocks_removed_uids') ELSE '[]' END) AS j WHERE j.type = 'text'
    UNION ALL SELECT j.value FROM json_each(CASE WHEN json_type(NEW.payload, '$.blocked_by_added_uids') = 'array' THEN json_extract(NEW.payload, '$.blocked_by_added_uids') ELSE '[]' END) AS j WHERE j.type = 'text'
    UNION ALL SELECT j.value FROM json_each(CASE WHEN json_type(NEW.payload, '$.blocked_by_removed_uids') = 'array' THEN json_extract(NEW.payload, '$.blocked_by_removed_uids') ELSE '[]' END) AS j WHERE j.type = 'text'
    UNION ALL SELECT j.value FROM json_each(CASE WHEN json_type(NEW.payload, '$.related_added_uids') = 'array' THEN json_extract(NEW.payload, '$.related_added_uids') ELSE '[]' END) AS j WHERE j.type = 'text'
    UNION ALL SELECT j.value FROM json_each(CASE WHEN json_type(NEW.payload, '$.related_removed_uids') = 'array' THEN json_extract(NEW.payload, '$.related_removed_uids') ELSE '[]' END) AS j WHERE j.type = 'text'
  ) WHERE NEW.type = 'issue.links_changed' AND typeof(uid) = 'text' AND uid <> '';

  INSERT OR IGNORE INTO event_link_refs(issue_uid, event_id)
  SELECT uid, NEW.id FROM (
    SELECT NEW.issue_uid AS uid
    UNION ALL
    SELECT json_extract(j.value, '$.to_issue_uid')
      FROM json_each(CASE WHEN json_type(NEW.payload, '$.links') = 'array' THEN json_extract(NEW.payload, '$.links') ELSE '[]' END) AS j
     WHERE j.type = 'object' AND json_type(j.value, '$.to_issue_uid') = 'text'
  ) WHERE NEW.type IN ('issue.created','issue.snapshot')
      AND json_type(NEW.payload, '$.links') = 'array'
      AND json_array_length(NEW.payload, '$.links') > 0
      AND typeof(uid) = 'text' AND uid <> '';

  INSERT OR IGNORE INTO event_link_refs(issue_uid, event_id)
  SELECT uid, NEW.id FROM (
    SELECT NEW.issue_uid AS uid
    UNION ALL
    SELECT json_extract(j.value, '$.to_issue_uid')
      FROM json_each(CASE WHEN json_type(NEW.payload, '$.snapshot') = 'object' AND json_type(NEW.payload, '$.snapshot.links') = 'array' THEN json_extract(NEW.payload, '$.snapshot.links') ELSE '[]' END) AS j
     WHERE j.type = 'object' AND json_type(j.value, '$.to_issue_uid') = 'text'
  ) WHERE NEW.type = 'issue.moved'
      AND json_type(NEW.payload, '$.snapshot') = 'object'
      AND json_type(NEW.payload, '$.snapshot.links') = 'array'
      AND json_array_length(NEW.payload, '$.snapshot.links') > 0
      AND typeof(uid) = 'text' AND uid <> '';
END;
CREATE TRIGGER events_au_link_refs AFTER UPDATE OF type, issue_uid, payload ON events
WHEN OLD.type IN ('issue.linked','issue.unlinked','issue.links_changed','issue.created','issue.snapshot','issue.moved')
  OR NEW.type IN ('issue.linked','issue.unlinked','issue.links_changed','issue.created','issue.snapshot','issue.moved')
BEGIN
  DELETE FROM event_link_refs WHERE event_id = OLD.id;

  INSERT OR IGNORE INTO event_link_refs(issue_uid, event_id)
  SELECT uid, NEW.id FROM (
    SELECT NEW.issue_uid AS uid
    UNION ALL SELECT CASE WHEN json_type(NEW.payload, '$.from_uid') = 'text' THEN json_extract(NEW.payload, '$.from_uid') END
    UNION ALL SELECT CASE WHEN json_type(NEW.payload, '$.to_uid') = 'text' THEN json_extract(NEW.payload, '$.to_uid') END
    UNION ALL SELECT CASE WHEN json_type(NEW.payload, '$.link_from_uid') = 'text' THEN json_extract(NEW.payload, '$.link_from_uid') END
    UNION ALL SELECT CASE WHEN json_type(NEW.payload, '$.link_to_uid') = 'text' THEN json_extract(NEW.payload, '$.link_to_uid') END
  ) WHERE NEW.type IN ('issue.linked','issue.unlinked') AND typeof(uid) = 'text' AND uid <> '';

  INSERT OR IGNORE INTO event_link_refs(issue_uid, event_id)
  SELECT uid, NEW.id FROM (
    SELECT NEW.issue_uid AS uid
    UNION ALL SELECT CASE WHEN json_type(NEW.payload, '$.parent_set_uid') = 'text' THEN json_extract(NEW.payload, '$.parent_set_uid') END
    UNION ALL SELECT CASE WHEN json_type(NEW.payload, '$.parent_removed_uid') = 'text' THEN json_extract(NEW.payload, '$.parent_removed_uid') END
    UNION ALL SELECT j.value FROM json_each(CASE WHEN json_type(NEW.payload, '$.blocks_added_uids') = 'array' THEN json_extract(NEW.payload, '$.blocks_added_uids') ELSE '[]' END) AS j WHERE j.type = 'text'
    UNION ALL SELECT j.value FROM json_each(CASE WHEN json_type(NEW.payload, '$.blocks_removed_uids') = 'array' THEN json_extract(NEW.payload, '$.blocks_removed_uids') ELSE '[]' END) AS j WHERE j.type = 'text'
    UNION ALL SELECT j.value FROM json_each(CASE WHEN json_type(NEW.payload, '$.blocked_by_added_uids') = 'array' THEN json_extract(NEW.payload, '$.blocked_by_added_uids') ELSE '[]' END) AS j WHERE j.type = 'text'
    UNION ALL SELECT j.value FROM json_each(CASE WHEN json_type(NEW.payload, '$.blocked_by_removed_uids') = 'array' THEN json_extract(NEW.payload, '$.blocked_by_removed_uids') ELSE '[]' END) AS j WHERE j.type = 'text'
    UNION ALL SELECT j.value FROM json_each(CASE WHEN json_type(NEW.payload, '$.related_added_uids') = 'array' THEN json_extract(NEW.payload, '$.related_added_uids') ELSE '[]' END) AS j WHERE j.type = 'text'
    UNION ALL SELECT j.value FROM json_each(CASE WHEN json_type(NEW.payload, '$.related_removed_uids') = 'array' THEN json_extract(NEW.payload, '$.related_removed_uids') ELSE '[]' END) AS j WHERE j.type = 'text'
  ) WHERE NEW.type = 'issue.links_changed' AND typeof(uid) = 'text' AND uid <> '';

  INSERT OR IGNORE INTO event_link_refs(issue_uid, event_id)
  SELECT uid, NEW.id FROM (
    SELECT NEW.issue_uid AS uid
    UNION ALL
    SELECT json_extract(j.value, '$.to_issue_uid')
      FROM json_each(CASE WHEN json_type(NEW.payload, '$.links') = 'array' THEN json_extract(NEW.payload, '$.links') ELSE '[]' END) AS j
     WHERE j.type = 'object' AND json_type(j.value, '$.to_issue_uid') = 'text'
  ) WHERE NEW.type IN ('issue.created','issue.snapshot')
      AND json_type(NEW.payload, '$.links') = 'array'
      AND json_array_length(NEW.payload, '$.links') > 0
      AND typeof(uid) = 'text' AND uid <> '';

  INSERT OR IGNORE INTO event_link_refs(issue_uid, event_id)
  SELECT uid, NEW.id FROM (
    SELECT NEW.issue_uid AS uid
    UNION ALL
    SELECT json_extract(j.value, '$.to_issue_uid')
      FROM json_each(CASE WHEN json_type(NEW.payload, '$.snapshot') = 'object' AND json_type(NEW.payload, '$.snapshot.links') = 'array' THEN json_extract(NEW.payload, '$.snapshot.links') ELSE '[]' END) AS j
     WHERE j.type = 'object' AND json_type(j.value, '$.to_issue_uid') = 'text'
  ) WHERE NEW.type = 'issue.moved'
      AND json_type(NEW.payload, '$.snapshot') = 'object'
      AND json_type(NEW.payload, '$.snapshot.links') = 'array'
      AND json_array_length(NEW.payload, '$.snapshot.links') > 0
      AND typeof(uid) = 'text' AND uid <> '';
END;
CREATE TRIGGER events_ad_link_refs AFTER DELETE ON events
WHEN OLD.type IN ('issue.linked','issue.unlinked','issue.links_changed','issue.created','issue.snapshot','issue.moved')
BEGIN
  DELETE FROM event_link_refs WHERE event_id = OLD.id;
END;
CREATE INDEX idx_events_issue   ON events(issue_id, id) WHERE issue_id IS NOT NULL;
CREATE INDEX idx_events_related ON events(related_issue_id, id) WHERE related_issue_id IS NOT NULL;
CREATE INDEX idx_events_issue_uid ON events(issue_uid) WHERE issue_uid IS NOT NULL;
CREATE INDEX idx_events_issue_uid_id ON events(issue_uid, id) WHERE issue_uid IS NOT NULL;
CREATE INDEX idx_events_issue_status ON events(issue_uid, id) WHERE type IN ('issue.created','issue.snapshot','issue.restated','issue.closed','issue.reopened','issue.moved') OR (type = 'issue.updated' AND (json_type(payload, '$.status') IS NOT NULL OR json_type(payload, '$.closed_at') IS NOT NULL));
CREATE INDEX idx_events_moved_from ON events(json_extract(payload, '$.from_project_uid'), json_extract(payload, '$.from_short_id')) WHERE type = 'issue.moved';
CREATE INDEX idx_events_moved_from_id ON events(json_extract(payload, '$.from_project_uid'), id) WHERE type = 'issue.moved';
CREATE INDEX idx_events_claim_violated ON events(project_id, id) WHERE type = 'claim.violated';
CREATE INDEX idx_events_project_moves ON events(project_id, id) WHERE type = 'issue.moved';
CREATE INDEX idx_events_reset_from ON events(json_extract(payload, '$.from_project_uid'), json_extract(payload, '$.from_short_id')) WHERE type = 'sync.reset_required';
CREATE INDEX idx_events_reply_to ON events(json_extract(payload, '$.reply_to_uid')) WHERE type = 'issue.commented' AND json_extract(payload, '$.reply_to_uid') IS NOT NULL;
CREATE INDEX idx_events_related_issue_uid ON events(related_issue_uid) WHERE related_issue_uid IS NOT NULL;
CREATE INDEX idx_events_origin_instance ON events(origin_instance_uid);
CREATE INDEX idx_events_origin_project_id
  ON events(origin_instance_uid, project_id, id);
CREATE INDEX idx_events_hlc ON events(hlc_physical_ms, hlc_counter, origin_instance_uid, uid);
CREATE INDEX idx_events_content_hash ON events(content_hash);
CREATE INDEX idx_events_idempotency
  ON events(project_id, json_extract(payload, '$.idempotency_key'), created_at)
  WHERE type = 'issue.created' AND json_extract(payload, '$.idempotency_key') IS NOT NULL;
CREATE INDEX idx_events_close_idempotency
  ON events(project_id, json_extract(payload, '$.idempotency_key'), created_at)
  WHERE type = 'issue.closed' AND json_extract(payload, '$.idempotency_key') IS NOT NULL;

CREATE TABLE api_tokens (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  token_hash   TEXT NOT NULL UNIQUE,
  actor        TEXT NOT NULL,
  name         TEXT,
  scope_kind   TEXT,
  scope_project_uid TEXT,
  scope_root_issue_uid TEXT,
  expires_at   DATETIME,
  created_at   DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  last_used_at DATETIME,
  revoked_at   DATETIME,
  access       TEXT NOT NULL DEFAULT 'write',
  CHECK (length(token_hash) = 64),
  CHECK (length(trim(actor)) > 0),
  CHECK (actor <> 'bootstrap'),
  CHECK (name IS NULL OR length(trim(name)) > 0),
  CHECK (
    (scope_kind IS NULL AND scope_project_uid IS NULL AND scope_root_issue_uid IS NULL)
    OR
    (scope_kind = 'issue_subtree' AND length(scope_project_uid) = 26
      AND length(scope_root_issue_uid) = 26 AND expires_at IS NOT NULL)
  )
);

CREATE TABLE purge_log (
  id                          INTEGER PRIMARY KEY AUTOINCREMENT,
  uid                         TEXT NOT NULL UNIQUE,
  origin_instance_uid         TEXT NOT NULL,
  project_id                  INTEGER NOT NULL,   -- snapshot; no FK so audit survives any future project cleanup
  purged_issue_id             INTEGER NOT NULL,   -- the deleted issues.id; no FK (the row is gone)
  issue_uid                   TEXT,
  project_uid                 TEXT,
  project_name            TEXT NOT NULL,      -- snapshot of projects.name at purge time
  issue_title                 TEXT NOT NULL,
  issue_author                TEXT NOT NULL,
  comment_count               INTEGER NOT NULL,
  link_count                  INTEGER NOT NULL,
  label_count                 INTEGER NOT NULL,
  event_count                 INTEGER NOT NULL,
  events_deleted_min_id       INTEGER,            -- audit (min events.id deleted; NULL if none)
  events_deleted_max_id       INTEGER,            -- audit (max events.id deleted; NULL if none)
  purge_reset_after_event_id  INTEGER,            -- SSE reset cursor; subscribers with cursor < this must reset
  short_id                    TEXT,                -- short_id at purge time; tombstones reuse by future creates whose ULID suffix matches. NULL for v7→v8 cutover entries (pre-short_id era).
  actor                       TEXT NOT NULL,
  reason                      TEXT,
  purged_at                   DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  CHECK (length(trim(actor)) > 0),
  CHECK (length(uid) = 26),
  CHECK (length(origin_instance_uid) = 26),
  CHECK (
    short_id IS NULL OR (
      length(short_id) BETWEEN 4 AND 26
      AND short_id NOT GLOB '*[^0-9abcdefghjkmnpqrstvwxyz]*'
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
  id                          INTEGER PRIMARY KEY AUTOINCREMENT,
  uid                         TEXT NOT NULL UNIQUE,
  origin_instance_uid         TEXT NOT NULL,
  project_id                  INTEGER NOT NULL,   -- snapshot; no FK so audit survives the delete
  project_uid                 TEXT,               -- snapshot; project row is gone after purge
  project_name                TEXT NOT NULL,      -- snapshot of projects.name at purge time
  issue_count                 INTEGER NOT NULL,
  event_count                 INTEGER NOT NULL,   -- project-local events deleted (project_id = B)
  alias_count                 INTEGER NOT NULL,
  comment_count               INTEGER NOT NULL,
  link_count                  INTEGER NOT NULL,
  label_count                 INTEGER NOT NULL,
  claim_count                 INTEGER NOT NULL,
  pending_claim_request_count INTEGER NOT NULL,
  events_deleted_min_id       INTEGER,            -- min events.id deleted; NULL if none
  events_deleted_max_id       INTEGER,            -- max events.id deleted; NULL if none
  purge_reset_after_event_id  INTEGER,            -- SSE reset cursor; subscribers with cursor < this must reset
  actor                       TEXT NOT NULL,
  reason                      TEXT,
  purged_at                   DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  CHECK (length(trim(actor)) > 0),
  CHECK (length(uid) = 26),
  CHECK (length(origin_instance_uid) = 26)
);
CREATE INDEX idx_project_purge_log_reset
  ON project_purge_log(purge_reset_after_event_id) WHERE purge_reset_after_event_id IS NOT NULL;
CREATE INDEX idx_project_purge_log_project_reset
  ON project_purge_log(project_id, purge_reset_after_event_id) WHERE purge_reset_after_event_id IS NOT NULL;

CREATE TABLE federation_bindings (
  project_id              INTEGER PRIMARY KEY REFERENCES projects(id),
  role                    TEXT NOT NULL CHECK(role IN ('hub','spoke')),
  hub_url                 TEXT NOT NULL DEFAULT '',
  hub_project_id          INTEGER NOT NULL DEFAULT 0,
  hub_project_uid         TEXT NOT NULL,
  replay_horizon_event_id INTEGER NOT NULL DEFAULT 0,
  pull_cursor_event_id    INTEGER NOT NULL DEFAULT 0,
  push_enabled            INTEGER NOT NULL DEFAULT 0 CHECK(push_enabled IN (0,1)),
  push_cursor_event_id    INTEGER NOT NULL DEFAULT 0 CHECK(push_cursor_event_id >= 0),
  bound_actor             TEXT NOT NULL DEFAULT '',
  allow_insecure          INTEGER NOT NULL DEFAULT 0 CHECK(allow_insecure IN (0,1)),
  enabled                 INTEGER NOT NULL DEFAULT 1 CHECK(enabled IN (0,1)),
  created_at              DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  updated_at              DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  last_sync_at            DATETIME,
  relay_config TEXT,
  replay_generation INTEGER NOT NULL DEFAULT 0,
  CHECK (length(hub_project_uid) = 26),
  CHECK (role = 'hub' OR length(trim(hub_url)) > 0),
  CHECK (role = 'hub' OR hub_project_id > 0),
  CHECK (replay_horizon_event_id >= 0),
  CHECK (pull_cursor_event_id >= 0)
);
CREATE INDEX idx_federation_bindings_role_enabled
  ON federation_bindings(role, enabled);

CREATE TABLE federation_sync_status (
  project_id              INTEGER PRIMARY KEY REFERENCES projects(id),
  last_pull_started_at    DATETIME,
  last_pull_success_at    DATETIME,
  last_push_started_at    DATETIME,
  last_push_success_at    DATETIME,
  last_error_at           DATETIME,
  last_error              TEXT,
  last_reset_at           DATETIME
);

CREATE TABLE issue_sync_bindings (
  id               INTEGER PRIMARY KEY AUTOINCREMENT,
  project_id       INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  provider         TEXT NOT NULL,
  source_key       TEXT NOT NULL,
  remote_id        TEXT NOT NULL,
  display_name     TEXT NOT NULL,
  config_json      TEXT NOT NULL DEFAULT '{}' CHECK(json_valid(config_json)),
  enabled          INTEGER NOT NULL DEFAULT 1 CHECK(enabled IN (0,1)),
  interval_seconds INTEGER NOT NULL,
  last_cursor_at   DATETIME,
  created_at       DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  updated_at       DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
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
  binding_id              INTEGER PRIMARY KEY REFERENCES issue_sync_bindings(id) ON DELETE CASCADE,
  project_id              INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  sync_started_at         DATETIME,
  last_attempt_at         DATETIME,
  last_success_at         DATETIME,
  last_error_at           DATETIME,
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

CREATE TRIGGER trg_issue_sync_identity_immutable
BEFORE UPDATE OF provider, source_key, remote_id ON issue_sync_bindings
FOR EACH ROW BEGIN
  SELECT RAISE(ABORT, 'issue_sync_bindings provider/source_key/remote_id are immutable')
  WHERE NEW.provider <> OLD.provider
     OR NEW.source_key <> OLD.source_key
     OR NEW.remote_id <> OLD.remote_id;
END;

CREATE TABLE federation_quarantine (
  id             INTEGER PRIMARY KEY AUTOINCREMENT,
  project_id     INTEGER NOT NULL REFERENCES projects(id),
  direction      TEXT NOT NULL CHECK(direction IN ('push','pull')),
  first_event_id INTEGER NOT NULL CHECK(first_event_id >= 0),
  last_event_id  INTEGER NOT NULL CHECK(last_event_id >= first_event_id),
  event_uids     TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(event_uids)),
  error          TEXT NOT NULL,
  created_at     DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  skipped_at     DATETIME,
  skipped_by     TEXT,
  skip_reason    TEXT,
  CHECK (length(trim(error)) > 0),
  CHECK (skipped_at IS NULL OR length(trim(skipped_by)) > 0)
);
CREATE UNIQUE INDEX uniq_federation_quarantine_active
  ON federation_quarantine(project_id, direction, first_event_id)
  WHERE skipped_at IS NULL;

CREATE TABLE federation_enrollments (
  id                  INTEGER PRIMARY KEY AUTOINCREMENT,
  token_hash          TEXT NOT NULL UNIQUE,
  spoke_instance_uid  TEXT NOT NULL,
  project_id          INTEGER REFERENCES projects(id),
  capabilities        TEXT NOT NULL,
  bound_actor         TEXT NOT NULL,
  allow_adoption_snapshot_authors INTEGER NOT NULL DEFAULT 0 CHECK(allow_adoption_snapshot_authors IN (0,1)),
  adoption_baseline_open INTEGER NOT NULL DEFAULT 0 CHECK(adoption_baseline_open IN (0,1)),
  adoption_baseline_next_source_event_id INTEGER NOT NULL DEFAULT 0 CHECK(adoption_baseline_next_source_event_id >= 0),
  adoption_baseline_end_source_event_id INTEGER NOT NULL DEFAULT 0 CHECK(adoption_baseline_end_source_event_id >= 0),
  created_at          DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  updated_at          DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  revoked_at          DATETIME,
  relay_binding_uid TEXT UNIQUE,
  relay_protocol_version INTEGER NOT NULL DEFAULT 0,
  parent_token_id INTEGER REFERENCES api_tokens(id) DEFERRABLE INITIALLY DEFERRED,
  relay_reset_epoch INTEGER NOT NULL DEFAULT 1,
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
  id                  INTEGER PRIMARY KEY AUTOINCREMENT,
  claim_uid           TEXT NOT NULL UNIQUE,
  project_id          INTEGER NOT NULL REFERENCES projects(id),
  issue_id            INTEGER NOT NULL REFERENCES issues(id),
  issue_uid           TEXT NOT NULL,
  holder              TEXT NOT NULL,
  holder_instance_uid TEXT NOT NULL,
  client_kind         TEXT NOT NULL DEFAULT '',
  purpose             TEXT NOT NULL DEFAULT '',
  claim_kind          TEXT NOT NULL CHECK(claim_kind IN ('hard','timed')),
  acquired_at         DATETIME NOT NULL,
  expires_at          DATETIME,
  released_at         DATETIME,
  release_reason      TEXT,
  revision            INTEGER NOT NULL DEFAULT 1,
  updated_at          DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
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
  id              INTEGER PRIMARY KEY AUTOINCREMENT,
  request_uid     TEXT NOT NULL UNIQUE,
  project_id      INTEGER NOT NULL REFERENCES projects(id),
  issue_id        INTEGER NOT NULL REFERENCES issues(id),
  issue_uid       TEXT NOT NULL,
  holder          TEXT NOT NULL,
  holder_instance_uid TEXT NOT NULL DEFAULT '',
  client_kind     TEXT NOT NULL DEFAULT '',
  claim_kind      TEXT NOT NULL CHECK(claim_kind IN ('hard','timed')),
  ttl_seconds     INTEGER,
  purpose         TEXT NOT NULL DEFAULT '',
  requested_at    DATETIME NOT NULL,
  last_attempt_at DATETIME,
  last_error      TEXT,
  rejected_at     DATETIME,
  resolved_at     DATETIME,
  accepted_upstream INTEGER NOT NULL DEFAULT 0,
  CHECK (length(request_uid) = 26),
  CHECK (length(issue_uid) = 26),
  CHECK (length(trim(holder)) > 0)
);
CREATE UNIQUE INDEX uniq_pending_claim_active
  ON pending_claim_requests(issue_uid, holder_instance_uid, holder, client_kind)
  WHERE rejected_at IS NULL AND resolved_at IS NULL;
CREATE INDEX idx_pending_claim_requests_issue ON pending_claim_requests(issue_id);

CREATE TABLE meta (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
INSERT INTO meta(key, value) VALUES ('created_by_version', '0.1.0');

-- Index each issue, comment, and close message independently so writes only touch their document.
CREATE VIRTUAL TABLE issues_fts USING fts5(
  title, body,
  content='', tokenize='unicode61 remove_diacritics 0'
);
CREATE VIRTUAL TABLE comments_fts USING fts5(
  body,
  content='', tokenize='unicode61 remove_diacritics 0'
);

CREATE VIRTUAL TABLE close_messages_fts USING fts5(
  message,
  content='', tokenize='unicode61 remove_diacritics 0'
);

-- Contentless FTS5 deletes require the previously indexed values, so a change
-- to what kata_fold returns needs a schema step that rebuilds these tables.
-- Soft-deleted issues remain indexed for include-deleted searches.
CREATE TRIGGER issues_ai_fts AFTER INSERT ON issues BEGIN
  INSERT INTO issues_fts(rowid, title, body) VALUES (NEW.id, kata_fold(NEW.title), kata_fold(NEW.body));
END;
CREATE TRIGGER issues_au_fts AFTER UPDATE OF title, body ON issues BEGIN
  INSERT INTO issues_fts(issues_fts, rowid, title, body) VALUES ('delete', OLD.id, kata_fold(OLD.title), kata_fold(OLD.body));
  INSERT INTO issues_fts(rowid, title, body) VALUES (NEW.id, kata_fold(NEW.title), kata_fold(NEW.body));
END;
CREATE TRIGGER issues_ad_fts AFTER DELETE ON issues BEGIN
  INSERT INTO issues_fts(issues_fts, rowid, title, body) VALUES ('delete', OLD.id, kata_fold(OLD.title), kata_fold(OLD.body));
END;
CREATE TRIGGER comments_ai_fts AFTER INSERT ON comments BEGIN
  INSERT INTO comments_fts(rowid, body) VALUES (NEW.id, kata_fold(NEW.body));
END;
CREATE TRIGGER comments_au_fts AFTER UPDATE OF body ON comments BEGIN
  INSERT INTO comments_fts(comments_fts, rowid, body) VALUES ('delete', OLD.id, kata_fold(OLD.body));
  INSERT INTO comments_fts(rowid, body) VALUES (NEW.id, kata_fold(NEW.body));
END;
CREATE TRIGGER comments_ad_fts AFTER DELETE ON comments BEGIN
  INSERT INTO comments_fts(comments_fts, rowid, body) VALUES ('delete', OLD.id, kata_fold(OLD.body));
END;

CREATE TRIGGER events_ai_close_fts AFTER INSERT ON events
WHEN NEW.type = 'issue.closed' AND json_type(NEW.payload, '$.message') = 'text'
  AND json_extract(NEW.payload, '$.message') <> ''
BEGIN
  INSERT INTO close_messages_fts(rowid, message) VALUES (NEW.id, kata_fold(json_extract(NEW.payload, '$.message')));
END;
CREATE TRIGGER events_ad_close_fts AFTER DELETE ON events
WHEN OLD.type = 'issue.closed' AND json_type(OLD.payload, '$.message') = 'text'
  AND json_extract(OLD.payload, '$.message') <> ''
BEGIN
  INSERT INTO close_messages_fts(close_messages_fts, rowid, message)
    VALUES ('delete', OLD.id, kata_fold(json_extract(OLD.payload, '$.message')));
END;

CREATE TABLE import_mappings (
  id                INTEGER PRIMARY KEY AUTOINCREMENT,
  source            TEXT NOT NULL,
  external_id       TEXT NOT NULL,
  object_type       TEXT NOT NULL CHECK(object_type IN ('issue','comment','label','link')),
  project_id        INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  issue_id          INTEGER REFERENCES issues(id) ON DELETE CASCADE,
  comment_id        INTEGER REFERENCES comments(id) ON DELETE CASCADE,
  link_id           INTEGER REFERENCES links(id) ON DELETE CASCADE,
  label             TEXT,
  source_updated_at DATETIME,
  imported_at       DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  observed_status    TEXT,
  observed_status_at DATETIME,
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
  project_id         INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  owner_project_id   INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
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
  id                       INTEGER PRIMARY KEY AUTOINCREMENT,
  uid                      TEXT NOT NULL UNIQUE,
  project_id               INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  issue_id                 INTEGER NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
  root_mapping_id          INTEGER NOT NULL REFERENCES import_mappings(id) ON DELETE CASCADE,
  connector_instance       TEXT NOT NULL,
  external_root_key        TEXT NOT NULL,
  external_account_key     TEXT NOT NULL,
  active                   INTEGER NOT NULL DEFAULT 1 CHECK(active IN (0,1)),
  enabled                  INTEGER NOT NULL DEFAULT 1 CHECK(enabled IN (0,1)),
  paused_reason            TEXT NOT NULL DEFAULT '',
  receive_comments         INTEGER NOT NULL DEFAULT 1 CHECK(receive_comments IN (0,1)),
  receive_comments_after   DATETIME,
  publish_comments         INTEGER NOT NULL DEFAULT 0 CHECK(publish_comments IN (0,1)),
  publish_comments_after   DATETIME,
  complete_external        INTEGER NOT NULL DEFAULT 1 CHECK(complete_external IN (0,1)),
  claim_token              TEXT NOT NULL DEFAULT '',
  claim_started_at         DATETIME,
  last_external_state      TEXT NOT NULL DEFAULT '',
  last_external_revision   TEXT NOT NULL DEFAULT '',
  pending_comment_uid      TEXT NOT NULL DEFAULT '',
  pending_comment_started_at DATETIME,
  last_attempt_at          DATETIME,
  last_success_at          DATETIME,
  last_error_at            DATETIME,
  last_error               TEXT NOT NULL DEFAULT '',
  consecutive_failures     INTEGER NOT NULL DEFAULT 0 CHECK(consecutive_failures >= 0),
  next_attempt_at          DATETIME,
  created_at               DATETIME NOT NULL,
  updated_at               DATETIME NOT NULL,
  unbound_at               DATETIME,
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
  id                 INTEGER PRIMARY KEY AUTOINCREMENT,
  connector_instance TEXT NOT NULL,
  kata_field          TEXT NOT NULL CHECK(kata_field IN ('scheduled_on','deadline_on')),
  external_field_id   TEXT NOT NULL,
  external_field_name TEXT NOT NULL,
  accepted_kinds_json TEXT NOT NULL CHECK(json_valid(accepted_kinds_json)),
  nullable            INTEGER NOT NULL CHECK(nullable IN (0,1)),
  writable            INTEGER NOT NULL CHECK(writable IN (0,1)),
  schema_revision     TEXT NOT NULL,
  active              INTEGER NOT NULL DEFAULT 1 CHECK(active IN (0,1)),
  created_at          DATETIME NOT NULL,
  updated_at          DATETIME NOT NULL
);
CREATE UNIQUE INDEX idx_external_field_mappings_active
  ON external_field_mappings(connector_instance, kata_field) WHERE active = 1;

CREATE TABLE external_field_states (
  binding_id        INTEGER NOT NULL REFERENCES external_root_bindings(id) ON DELETE CASCADE,
  mapping_id        INTEGER NOT NULL REFERENCES external_field_mappings(id),
  baseline_json     TEXT CHECK(baseline_json IS NULL OR json_valid(baseline_json)),
  conflicted        INTEGER NOT NULL DEFAULT 0 CHECK(conflicted IN (0,1)),
  conflict_kata     TEXT CHECK(conflict_kata IS NULL OR json_valid(conflict_kata)),
  conflict_external TEXT CHECK(conflict_external IS NULL OR json_valid(conflict_external)),
  conflict_at       DATETIME,
  updated_at        DATETIME NOT NULL,
  PRIMARY KEY(binding_id, mapping_id)
);

-- Dormant native cron definitions and attributed run history.
CREATE TABLE cron_jobs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  uid TEXT NOT NULL UNIQUE CHECK (length(uid) = 26 AND substr(uid,1,1) BETWEEN '0' AND '7' AND uid NOT GLOB '*[^0-9A-HJKMNP-TV-Z]*'),
  project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE RESTRICT,
  name TEXT NOT NULL CHECK (length(trim(name)) BETWEEN 1 AND 256),
  definition_json TEXT NOT NULL CHECK (COALESCE((length(CAST(definition_json AS BLOB)) <= 262144 AND json_valid(definition_json) AND json_type(definition_json) = 'object' AND json_extract(definition_json, '$.version') = 1 AND json_type(definition_json, '$.version') = 'integer'), 0)),
  definition_event_uid TEXT NOT NULL CHECK (length(definition_event_uid) = 26 AND substr(definition_event_uid,1,1) BETWEEN '0' AND '7' AND definition_event_uid NOT GLOB '*[^0-9A-HJKMNP-TV-Z]*'),
  definition_hlc_json TEXT NOT NULL CHECK (COALESCE((length(CAST(definition_hlc_json AS BLOB)) <= 16384 AND json_valid(definition_hlc_json) AND json_type(definition_hlc_json) = 'object' AND json_extract(definition_hlc_json, '$.version') = 1 AND json_type(definition_hlc_json, '$.version') = 'integer' AND (json_type(definition_hlc_json, '$.physical_ms') = 'integer' AND json_extract(definition_hlc_json, '$.physical_ms') >= 0) AND (json_type(definition_hlc_json, '$.counter') = 'integer' AND json_extract(definition_hlc_json, '$.counter') >= 0)), 0)),
  author TEXT NOT NULL CHECK (length(trim(author)) > 0),
  revision INTEGER NOT NULL DEFAULT 1 CHECK (revision >= 1),
  created_at DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  updated_at DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  deleted_at DATETIME
);
CREATE INDEX idx_cron_jobs_project_name ON cron_jobs(project_id,name) WHERE deleted_at IS NULL;

CREATE TABLE cron_workflows (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  uid TEXT NOT NULL UNIQUE CHECK (length(uid) = 26 AND substr(uid,1,1) BETWEEN '0' AND '7' AND uid NOT GLOB '*[^0-9A-HJKMNP-TV-Z]*'),
  project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE RESTRICT,
  name TEXT NOT NULL CHECK (length(trim(name)) BETWEEN 1 AND 256),
  definition_json TEXT NOT NULL CHECK (COALESCE((length(CAST(definition_json AS BLOB)) <= 262144 AND json_valid(definition_json) AND json_type(definition_json) = 'object' AND json_extract(definition_json, '$.version') = 1 AND json_type(definition_json, '$.version') = 'integer'), 0)),
  definition_event_uid TEXT NOT NULL CHECK (length(definition_event_uid) = 26 AND substr(definition_event_uid,1,1) BETWEEN '0' AND '7' AND definition_event_uid NOT GLOB '*[^0-9A-HJKMNP-TV-Z]*'),
  definition_hlc_json TEXT NOT NULL CHECK (COALESCE((length(CAST(definition_hlc_json AS BLOB)) <= 16384 AND json_valid(definition_hlc_json) AND json_type(definition_hlc_json) = 'object' AND json_extract(definition_hlc_json, '$.version') = 1 AND json_type(definition_hlc_json, '$.version') = 'integer' AND (json_type(definition_hlc_json, '$.physical_ms') = 'integer' AND json_extract(definition_hlc_json, '$.physical_ms') >= 0) AND (json_type(definition_hlc_json, '$.counter') = 'integer' AND json_extract(definition_hlc_json, '$.counter') >= 0)), 0)),
  author TEXT NOT NULL CHECK (length(trim(author)) > 0),
  revision INTEGER NOT NULL DEFAULT 1 CHECK (revision >= 1),
  created_at DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  updated_at DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  deleted_at DATETIME
);
CREATE INDEX idx_cron_workflows_project_name ON cron_workflows(project_id,name) WHERE deleted_at IS NULL;

CREATE TABLE cron_runs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  uid TEXT NOT NULL UNIQUE CHECK (length(uid) = 26 AND substr(uid,1,1) BETWEEN '0' AND '7' AND uid NOT GLOB '*[^0-9A-HJKMNP-TV-Z]*'),
  project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE RESTRICT,
  job_uid TEXT CHECK (job_uid IS NULL OR (length(job_uid) = 26 AND substr(job_uid,1,1) BETWEEN '0' AND '7' AND job_uid NOT GLOB '*[^0-9A-HJKMNP-TV-Z]*')),
  definition_event_uid TEXT CHECK (definition_event_uid IS NULL OR (length(definition_event_uid) = 26 AND substr(definition_event_uid,1,1) BETWEEN '0' AND '7' AND definition_event_uid NOT GLOB '*[^0-9A-HJKMNP-TV-Z]*')),
  workflow_uid TEXT CHECK (workflow_uid IS NULL OR (length(workflow_uid) = 26 AND substr(workflow_uid,1,1) BETWEEN '0' AND '7' AND workflow_uid NOT GLOB '*[^0-9A-HJKMNP-TV-Z]*')),
  workflow_definition_event_uid TEXT CHECK (workflow_definition_event_uid IS NULL OR (length(workflow_definition_event_uid) = 26 AND substr(workflow_definition_event_uid,1,1) BETWEEN '0' AND '7' AND workflow_definition_event_uid NOT GLOB '*[^0-9A-HJKMNP-TV-Z]*')),
  occurrence_key TEXT CHECK (occurrence_key IS NULL OR length(occurrence_key) BETWEEN 1 AND 1024),
  issue_uid TEXT CHECK (issue_uid IS NULL OR (length(issue_uid) = 26 AND substr(issue_uid,1,1) BETWEEN '0' AND '7' AND issue_uid NOT GLOB '*[^0-9A-HJKMNP-TV-Z]*')),
  actor TEXT NOT NULL CHECK (length(trim(actor)) > 0 AND length(CAST(actor AS BLOB)) <= 256),
  teammate TEXT CHECK (teammate IS NULL OR (length(trim(teammate)) > 0 AND length(CAST(teammate AS BLOB)) <= 256)),
  executor_label TEXT CHECK (executor_label IS NULL OR (length(trim(executor_label)) > 0 AND length(CAST(executor_label AS BLOB)) <= 256)),
  status TEXT NOT NULL,
  summary_json TEXT NOT NULL DEFAULT '{"version":1}' CHECK (COALESCE((length(CAST(summary_json AS BLOB)) <= 65536 AND json_valid(summary_json) AND json_type(summary_json) = 'object' AND json_extract(summary_json, '$.version') = 1 AND json_type(summary_json, '$.version') = 'integer' AND (json_type(summary_json, '$.input_tokens') IS NULL OR (json_type(summary_json, '$.input_tokens') = 'integer' AND json_extract(summary_json, '$.input_tokens') >= 0)) AND (json_type(summary_json, '$.output_tokens') IS NULL OR (json_type(summary_json, '$.output_tokens') = 'integer' AND json_extract(summary_json, '$.output_tokens') >= 0))), 0)),
  revision INTEGER NOT NULL DEFAULT 1 CHECK (revision >= 1),
  created_at DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f','now') || '000000Z') CHECK (length(created_at) = 30 AND created_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9].[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]Z'),
  started_at DATETIME,
  ended_at DATETIME,
  updated_at DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  CHECK ((job_uid IS NULL) = (definition_event_uid IS NULL)),
  CHECK ((workflow_uid IS NULL) = (workflow_definition_event_uid IS NULL)),
  CHECK (job_uid IS NOT NULL OR workflow_uid IS NOT NULL)
);
CREATE INDEX idx_cron_runs_project_time ON cron_runs(project_id,created_at,uid);
CREATE INDEX idx_cron_runs_job_time ON cron_runs(project_id,job_uid,created_at,uid);
CREATE INDEX idx_cron_runs_project_skipped ON cron_runs(project_id) WHERE status='skipped';
CREATE INDEX idx_events_project_cron ON events(project_id) WHERE type LIKE 'cron.%';
CREATE INDEX idx_events_cron_summary_v2 ON events(project_id) WHERE type IN ('cron.run.observed','cron.run.snapshot') AND (json_type(payload,'$.summary.reason') IS NOT NULL OR json_type(payload,'$.summary.trigger') IS NOT NULL OR json_type(payload,'$.summary.usage') IS NOT NULL OR json_type(payload,'$.summary.steps') IS NOT NULL OR json_type(payload,'$.summary.log_ref') IS NOT NULL);
CREATE INDEX idx_cron_runs_summary_v2 ON cron_runs(project_id) WHERE (json_type(summary_json,'$.reason') IS NOT NULL OR json_type(summary_json,'$.trigger') IS NOT NULL OR json_type(summary_json,'$.usage') IS NOT NULL OR json_type(summary_json,'$.steps') IS NOT NULL OR json_type(summary_json,'$.log_ref') IS NOT NULL);
CREATE INDEX idx_events_cron_run_uid ON events(project_id, type, json_extract(payload,'$.uid')) WHERE type LIKE 'cron.%';

-- Teams are daemon-local actor groups; restricted empty policies stay restricted.
CREATE TABLE teams (
 uid TEXT PRIMARY KEY,
 name TEXT NOT NULL UNIQUE,
 revision INTEGER NOT NULL DEFAULT 1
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
 revision INTEGER NOT NULL DEFAULT 1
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
 revision INTEGER NOT NULL DEFAULT 1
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
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 project_uid TEXT NOT NULL REFERENCES projects(uid) ON DELETE CASCADE,
 binding_uid TEXT NOT NULL,
 stream TEXT NOT NULL,
 reset_epoch INTEGER NOT NULL,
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
 reset_epoch INTEGER NOT NULL,
 sequence INTEGER NOT NULL,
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
 reset_epoch INTEGER NOT NULL,
 offered_through INTEGER NOT NULL DEFAULT 0,
 accepted_through INTEGER NOT NULL DEFAULT 0,
 emitted_through INTEGER NOT NULL DEFAULT 0,
 acknowledged_through INTEGER NOT NULL DEFAULT 0,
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
  vector_byte_size INTEGER NOT NULL,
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
  secret_enc BLOB NOT NULL,
  previous_secret_enc BLOB,
  previous_secret_until TEXT,
  verified_at TEXT,
  incarnation TEXT NOT NULL,
  generation INTEGER NOT NULL DEFAULT 0,
  state TEXT NOT NULL,
  end_reason TEXT NOT NULL DEFAULT '',
  expires_at TEXT,
  dirty INTEGER NOT NULL DEFAULT 0,
  catalog_version TEXT NOT NULL DEFAULT '',
  pending_kind TEXT,
  pending_message_id TEXT,
  pending_body BLOB,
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

CREATE INDEX idx_events_next_claim ON events(project_id, json_extract(payload, '$.idempotency_key'), id DESC) WHERE type = 'issue.assigned';
