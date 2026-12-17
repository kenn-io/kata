ALTER TABLE comments
  ADD COLUMN finding_severity TEXT,
  ADD COLUMN finding_scope TEXT,
  ADD COLUMN finding_key TEXT,
  ADD COLUMN finding_disposition TEXT;
