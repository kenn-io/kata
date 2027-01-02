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

ALTER TABLE federation_bindings ADD COLUMN replay_generation BIGINT NOT NULL DEFAULT 0;
