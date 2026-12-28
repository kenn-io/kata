package db

import (
	"time"
)

// CronPrunedEventMetadataPrefix retains pruned observation event hashes in
// daemon-local meta (<prefix><project_uid>.<event_uid> -> content_hash) so
// direct writable replicas retrying unacknowledged pushes after pruning are
// acknowledged as duplicates instead of recreating deleted runs.
const CronPrunedEventMetadataPrefix = "cron_pruned_event."

// PruneCronRuns selects one batch of old terminal run evidence at its authority.
// Before is an absolute instant. The daemon additionally enforces a 24h age.
type PruneCronRuns struct {
	ProjectID           int64
	Actor               string
	Before              time.Time
	Keep, Limit         int
	JobUID, WorkflowUID string
	DryRun              bool
}

// CronRunPruneGroup describes one job or workflow group in the selected batch.
type CronRunPruneGroup struct {
	JobUID          *string        `json:"job_uid,omitempty"`
	WorkflowUID     *string        `json:"workflow_uid,omitempty"`
	Name            string         `json:"name,omitempty"`
	Pruned          int            `json:"pruned"`
	Retained        int            `json:"retained"`
	Counts          map[string]int `json:"counts"`
	OldestCreatedAt time.Time      `json:"oldest_created_at"`
	NewestCreatedAt time.Time      `json:"newest_created_at"`
}

// CronRunPruneResult reports the selected batch for preview or deletion.
type CronRunPruneResult struct {
	AuditEvent          *Event              `json:"-"`
	ResetAfterEventID   int64               `json:"-"`
	DryRun              bool                `json:"dry_run"`
	Pruned              int                 `json:"pruned"`
	Retained            int                 `json:"retained"`
	EventsDeleted       int                 `json:"events_deleted"`
	More                bool                `json:"more"`
	ReplicasWillRebuild bool                `json:"replicas_will_rebuild,omitempty"`
	Groups              []CronRunPruneGroup `json:"groups"`
}
