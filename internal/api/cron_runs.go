package api

import (
	"time"

	"go.kenn.io/kata/internal/agentsview"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
)

// CronRunReasonAPIVersion is the first daemon API that applies run reason filters.
const CronRunReasonAPIVersion = "0.102.0"

// CronRun is flat, bounded, independently attributed public evidence.
type CronRun struct {
	db.CronRunView `json:",inline"`
	Staleness      *cron.RunStaleness `json:"staleness,omitempty"`
}

// CronRunFrom maps a run and its read-time names to its public representation.
func CronRunFrom(value db.CronRunView) CronRun { return CronRun{CronRunView: value} }

// CronProjectRequest scopes a cron operation to one project.
type CronProjectRequest struct {
	ProjectID int64 `path:"project_id"`
}

// CronExecutionPolicy advertises daemon-local execution consent for adapters.
type CronExecutionPolicy struct {
	Replica     bool   `json:"replica"`
	Mode        string `json:"mode" enum:"none,owned,all"`
	MemberActor string `json:"member_actor,omitempty"`
	Source      string `json:"source" enum:"local,replica_default,project"`
}

// CronCapabilitiesResponse advertises ordinary read-only feature support.
type CronCapabilitiesResponse struct {
	EventFeatures string `header:"X-Kata-Event-Features"`
	Body          struct {
		ProjectRevision int64                `json:"project_revision"`
		ProjectUID      string               `json:"project_uid"`
		EventFeatures   []string             `json:"event_features"`
		Execution       *CronExecutionPolicy `json:"execution,omitempty"`
		ProjectPause    *CronProjectPause    `json:"project_pause"`
		Controls        []string             `json:"controls,omitempty"`
		Usage           *CronUsageSource     `json:"usage,omitempty"`
		Features        []string             `json:"features,omitempty"`
	}
}

// ObserveCronRunBody replaces evidence for a caller-retained run UID.
type ObserveCronRunBody struct {
	Actor                      string       `json:"actor,omitempty"`
	JobUID                     *string      `json:"job_uid,omitempty"`
	DefinitionEventUID         *string      `json:"definition_event_uid,omitempty"`
	WorkflowUID                *string      `json:"workflow_uid,omitempty"`
	WorkflowDefinitionEventUID *string      `json:"workflow_definition_event_uid,omitempty"`
	OccurrenceKey              *string      `json:"occurrence_key,omitempty"`
	IssueUID                   *string      `json:"issue_uid,omitempty"`
	Teammate                   *string      `json:"teammate,omitempty" nullable:"true"`
	ExecutorLabel              *string      `json:"executor_label,omitempty"`
	Status                     string       `json:"status" enum:"running,succeeded,failed,cancelled,unknown,skipped"`
	Summary                    cron.Summary `json:"summary"`
	StartedAt                  *time.Time   `json:"started_at,omitempty"`
	EndedAt                    *time.Time   `json:"ended_at,omitempty"`
	ExpectedRevision           int64        `json:"expected_revision" minimum:"0"`
}

// Native applies the admitted actor and project to the portable input.
func (b ObserveCronRunBody) Native(projectID int64, runUID, actor string) db.ObserveCronRun {
	return db.ObserveCronRun{ProjectID: projectID, UID: runUID, Actor: actor, JobUID: b.JobUID, DefinitionEventUID: b.DefinitionEventUID, WorkflowUID: b.WorkflowUID, WorkflowDefinitionEventUID: b.WorkflowDefinitionEventUID, OccurrenceKey: b.OccurrenceKey, IssueUID: b.IssueUID, Teammate: b.Teammate, ExecutorLabel: b.ExecutorLabel, Status: b.Status, Summary: b.Summary, StartedAt: b.StartedAt, EndedAt: b.EndedAt, ExpectedRevision: b.ExpectedRevision}
}

// CronRunRequest identifies one independent run within its project.
type CronRunRequest struct {
	CronProjectRequest
	RunUID string `path:"run_uid"`
}

// ObserveCronRunRequest pairs immutable run identity with reported evidence.
type ObserveCronRunRequest struct {
	CronRunRequest
	Body ObserveCronRunBody
}

// CronRunResponse returns one flat observation without execution authority.
type CronRunResponse struct {
	Body struct {
		Run CronRun `json:"run"`
	}
}

// ObserveCronRunResponse returns evidence and its exact committed events.
type ObserveCronRunResponse struct {
	Body struct {
		Run      CronRun    `json:"run"`
		Events   []db.Event `json:"events"`
		Replayed bool       `json:"replayed"`
	}
}

// CronRunsRequest selects a bounded project-scoped history page.
type CronRunsRequest struct {
	Reason string `query:"reason" doc:"Structured reason code, or an exact legacy reason first line"`
	CronProjectRequest
	JobUID    string   `query:"job_uid"`
	Statuses  []string `query:"status,explode" maxItems:"6" enum:"running,succeeded,failed,cancelled,unknown,skipped" doc:"List only runs with any of these statuses; repeat the parameter for several"`
	Limit     int      `query:"limit" minimum:"0" maximum:"100"`
	BeforeUID string   `query:"before_uid"`
}

// CronRunsResponse returns evidence and an optional ordinary page cursor.
type CronRunsResponse struct {
	Body struct {
		Runs          []CronRun `json:"runs"`
		NextBeforeUID string    `json:"next_before_uid,omitempty"`
	}
}
// CronRunStatsRequest selects an execution-time window and optional filter.
type CronRunStatsRequest struct {
	CronProjectRequest
	JobUID      string `query:"job_uid"`
	WorkflowUID string `query:"workflow_uid"`
	Since       string `query:"since"`
	Until       string `query:"until"`
	Bucket      string `query:"bucket"`
	Timezone    string `query:"timezone"`
}

// CronRunStatsWindow identifies the execution-time window summarized.
type CronRunStatsWindow struct {
	Since time.Time `json:"since"`
	Until time.Time `json:"until"`
}

// CronRunStatsAPIVersion is the first daemon API supporting this read.
const CronRunStatsAPIVersion = "0.89.0"

// CronRunStatsResponseBody reports statistics over retained runs.
type CronRunStatsResponseBody struct {
	ProjectUID  string             `json:"project_uid"`
	JobUID      string             `json:"job_uid,omitempty"`
	WorkflowUID string             `json:"workflow_uid,omitempty"`
	Window      CronRunStatsWindow `json:"window"`
	Truncated   bool               `json:"truncated"`
	cron.RunStatistics
}

// CronRunStatsResponse wraps the statistics body.
type CronRunStatsResponse struct{ Body CronRunStatsResponseBody }

// CronUsageSource advertises whether live run cost is available.
type CronUsageSource struct {
	Source string `json:"source" enum:"none,agentsview"`
}

// CronUsageCacheControl protects both successful and error responses.
const CronUsageCacheControl = "private, no-store"

// CronUsageResponse is private because it spends an operator credential.
type CronUsageResponse struct {
	Body agentsview.RunUsage
}
