ALTER TABLE events ADD COLUMN hlc_excluded INTEGER NOT NULL DEFAULT 0;
CREATE INDEX idx_events_eligible_hlc ON events(hlc_physical_ms, hlc_counter) WHERE hlc_excluded=0;
