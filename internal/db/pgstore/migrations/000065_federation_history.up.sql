CREATE TABLE federation_history_transfers (
 project_id BIGINT NOT NULL REFERENCES federation_bindings(project_id) ON DELETE CASCADE,
 issue_uid TEXT NOT NULL REFERENCES issues(uid) ON DELETE CASCADE,
 horizon_event_id BIGINT NOT NULL,
 acknowledged_through_event_id BIGINT NOT NULL DEFAULT 0,
 complete INTEGER NOT NULL DEFAULT 0,
 started_at TEXT NOT NULL,
 PRIMARY KEY(project_id,issue_uid)
);
CREATE TABLE federation_history_events (
 project_id BIGINT NOT NULL,
 issue_uid TEXT NOT NULL,
 event_uid TEXT NOT NULL,
 hub_event_id BIGINT NOT NULL,
 content_hash TEXT NOT NULL,
 envelope TEXT NOT NULL,
 PRIMARY KEY(project_id,event_uid),
 UNIQUE(project_id,issue_uid,hub_event_id),
 FOREIGN KEY(project_id,issue_uid) REFERENCES federation_history_transfers(project_id,issue_uid) ON DELETE CASCADE
);
