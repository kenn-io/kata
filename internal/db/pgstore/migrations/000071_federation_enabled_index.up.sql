CREATE INDEX idx_events_federation_enabled ON events(project_id, id) WHERE type = 'project.federation_enabled';
ANALYZE events;
