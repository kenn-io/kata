ALTER TABLE issue_sync_bindings DROP CONSTRAINT issue_sync_bindings_project_id_key;

CREATE UNIQUE INDEX idx_issue_sync_bindings_identity ON issue_sync_bindings(project_id, source_key);
CREATE UNIQUE INDEX idx_issue_sync_bindings_provider ON issue_sync_bindings(project_id, provider);
