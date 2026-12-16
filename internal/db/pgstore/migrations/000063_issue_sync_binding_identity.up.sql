ALTER TABLE issue_sync_bindings DROP CONSTRAINT IF EXISTS issue_sync_bindings_project_id_key;

CREATE UNIQUE INDEX IF NOT EXISTS idx_issue_sync_bindings_identity ON issue_sync_bindings(project_id, provider, source_key);
