CREATE INDEX idx_events_project_created ON events(project_id, created_at);
CREATE INDEX idx_events_project_type_id ON events(project_id, type text_pattern_ops, id);
ANALYZE events;
