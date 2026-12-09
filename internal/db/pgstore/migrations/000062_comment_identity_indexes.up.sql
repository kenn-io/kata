CREATE INDEX idx_comments_reply_to_handle ON comments((lower(substr(reply_to_uid, 21))));
CREATE INDEX idx_federation_entity_provenance_upper ON federation_entity_provenance(project_uid,kind,(upper(entity_uid)));
ANALYZE comments;
ANALYZE federation_entity_provenance;
CREATE INDEX idx_events_reply_to_lower ON events((lower(payload::jsonb->>'reply_to_uid'))) WHERE type = 'issue.commented';
ANALYZE events;
