package db

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"time"

	"go.kenn.io/kata/internal/cron"
)

// CronRun is independently attributed evidence. Its UID identifies one
// execution; occurrence keys and issue references are descriptive, not unique.
type CronRun struct {
	ID                         int64        `json:"id"`
	UID                        string       `json:"uid"`
	ProjectID                  int64        `json:"project_id"`
	JobUID                     *string      `json:"job_uid,omitempty"`
	DefinitionEventUID         *string      `json:"definition_event_uid,omitempty"`
	WorkflowUID                *string      `json:"workflow_uid,omitempty"`
	WorkflowDefinitionEventUID *string      `json:"workflow_definition_event_uid,omitempty"`
	OccurrenceKey              *string      `json:"occurrence_key,omitempty"`
	IssueUID                   *string      `json:"issue_uid,omitempty"`
	Actor                      string       `json:"actor"`
	Teammate                   *string      `json:"teammate,omitempty"`
	ExecutorLabel              *string      `json:"executor_label,omitempty"`
	Status                     string       `json:"status"`
	Summary                    cron.Summary `json:"summary"`
	Revision                   int64        `json:"revision"`
	CreatedAt                  time.Time    `json:"created_at"`
	StartedAt                  *time.Time   `json:"started_at,omitempty"`
	EndedAt                    *time.Time   `json:"ended_at,omitempty"`
	UpdatedAt                  time.Time    `json:"updated_at"`
}

// CronRunView is a run as the API reads it: the stored observation plus the
// names its references resolve to at read time, deleted referents included.
// The names are not stored, so only this type carries them; CronRun, exports
// and federated payloads cannot.
type CronRunView struct {
	CronRun
	JobName      *string `json:"job_name,omitempty"`
	WorkflowName *string `json:"workflow_name,omitempty"`
	IssueShortID *string `json:"issue_short_id,omitempty"`
}

// ObserveCronRun replaces the mutable evidence of one immutable identity.
// ExpectedRevision is zero for creation; exact retries return the current row.
type ObserveCronRun struct {
	Access                     CronAccessCheck
	ProjectID                  int64
	UID                        string
	JobUID                     *string
	DefinitionEventUID         *string
	WorkflowUID                *string
	WorkflowDefinitionEventUID *string
	OccurrenceKey              *string
	IssueUID                   *string
	Actor                      string
	Teammate                   *string
	ExecutorLabel              *string
	Status                     string
	Summary                    cron.Summary
	StartedAt                  *time.Time
	EndedAt                    *time.Time
	ExpectedRevision           int64
	// ReplayOnly returns an authorized exact replay without mutating state.
	// When the observation is fresh or differs from the stored row, ObserveRun
	// returns Replayed=false with no error and no written events.
	ReplayOnly bool
}

// CronRunObservationResult retains the row and exact events of one write.
type CronRunObservationResult struct {
	Run      CronRunView `json:"run"`
	Events   []Event     `json:"events"`
	Replayed bool        `json:"replayed"`
}

// CronRunList bounds and scopes ordinary run-history pagination. A positive
// ProjectID reads that project's history. Otherwise the page spans the fleet:
// the active, authorized projects in ProjectIDs, or all of them when nil.
type CronRunList struct {
	ProjectID  int64
	ProjectIDs []int64
	CronRunFilters
	Limit     int
	BeforeUID string
}

// CronJobExport is the portable backup representation of a job row.
type CronJobExport CronJob

// CronWorkflowExport is the portable backup representation of a workflow row.
type CronWorkflowExport CronWorkflow

// MarshalJSON preserves a held document in the existing definition member.
func (v CronWorkflowExport) MarshalJSON() ([]byte, error) {
	type wire struct {
		CronDefinition
		Definition jsontext.Value `json:"definition"`
	}
	raw := v.RawDefinition
	if len(raw) == 0 {
		var err error
		raw, err = json.Marshal(v.Definition)
		if err != nil {
			return nil, err
		}
	}
	return json.Marshal(wire{CronDefinition: v.CronDefinition, Definition: raw})
}

// UnmarshalJSON keeps the original representation when strict reads refuse it.
func (v *CronWorkflowExport) UnmarshalJSON(input []byte) error {
	var wire struct {
		CronDefinition
		Definition jsontext.Value `json:"definition"`
	}
	if err := json.Unmarshal(input, &wire, json.RejectUnknownMembers(true)); err != nil {
		return err
	}
	definition, err := cron.DecodeHistoricalWorkflow(wire.Definition)
	if err != nil {
		return err
	}
	*v = CronWorkflowExport{CronDefinition: wire.CronDefinition, Definition: definition}
	if _, err := cron.DecodeWorkflow(wire.Definition); err != nil {
		v.RawDefinition = append(jsontext.Value(nil), wire.Definition...)
	}
	return nil
}

// CronRunExport is the portable backup representation of a run observation.
type CronRunExport CronRun

// ImportKind identifies a portable shared job record.
func (*CronJobExport) ImportKind() string { return ImportKindCronJob }

// ImportKind identifies a portable shared workflow record.
func (*CronWorkflowExport) ImportKind() string { return ImportKindCronWorkflow }

// ImportKind identifies a portable independent observation record.
func (*CronRunExport) ImportKind() string { return ImportKindCronRun }

// CronRunStatsQuery scopes a bounded execution-time scan.
type CronRunStatsQuery struct {
	ProjectID           int64
	JobUID, WorkflowUID string
	Since, Until        time.Time
}
