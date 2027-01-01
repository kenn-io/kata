DROP INDEX uniq_federation_quarantine_active;
CREATE UNIQUE INDEX uniq_federation_quarantine_active
  ON federation_quarantine(project_id, direction, first_event_id)
  WHERE skipped_at IS NULL;
