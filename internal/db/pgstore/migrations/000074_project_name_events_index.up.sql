CREATE INDEX idx_events_project_names ON events(id) WHERE type IN ('project.renamed', 'project.merged');
