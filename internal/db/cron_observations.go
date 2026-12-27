package db

import (
	"encoding/json/v2"
	"fmt"
	"reflect"
	"time"

	"go.kenn.io/kata/internal/cron"
)

// CronRunObservation is attributed portable evidence with immutable run identity.
type CronRunObservation struct {
	ProjectUID          string             `json:"project_uid"`
	ObservationEventUID string             `json:"observation_event_uid,omitempty"`
	ObservationHLC      *CronDefinitionHLC `json:"observation_hlc,omitempty"`

	UID                        string       `json:"uid"`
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

// NewCronRunObservation attaches portable project identity to a stored run.
func NewCronRunObservation(run CronRun, projectUID string) CronRunObservation {
	return CronRunObservation{ProjectUID: projectUID, UID: run.UID, JobUID: run.JobUID, DefinitionEventUID: run.DefinitionEventUID, WorkflowUID: run.WorkflowUID, WorkflowDefinitionEventUID: run.WorkflowDefinitionEventUID, OccurrenceKey: run.OccurrenceKey, IssueUID: run.IssueUID, Actor: run.Actor, Teammate: run.Teammate, ExecutorLabel: run.ExecutorLabel, Status: run.Status, Summary: run.Summary, Revision: run.Revision, CreatedAt: run.CreatedAt, StartedAt: run.StartedAt, EndedAt: run.EndedAt, UpdatedAt: run.UpdatedAt}
}

// Run returns the observation fields without backend-local row identifiers.
func (v CronRunObservation) Run() CronRun {
	return CronRun{UID: v.UID, JobUID: v.JobUID, DefinitionEventUID: v.DefinitionEventUID, WorkflowUID: v.WorkflowUID, WorkflowDefinitionEventUID: v.WorkflowDefinitionEventUID, OccurrenceKey: v.OccurrenceKey, IssueUID: v.IssueUID, Actor: v.Actor, Teammate: v.Teammate, ExecutorLabel: v.ExecutorLabel, Status: v.Status, Summary: v.Summary, Revision: v.Revision, CreatedAt: v.CreatedAt, StartedAt: v.StartedAt, EndedAt: v.EndedAt, UpdatedAt: v.UpdatedAt}
}

// FoldCronRun retains original observation provenance through snapshots.
type FoldCronRun struct {
	CronRun
	ProjectUID          string
	ObservationEventUID string
	ObservationHLC      CronDefinitionHLC
}

// ParseCronRunObservation decodes and checks the run in an observation event.
func ParseCronRunObservation(e FoldEvent) (FoldCronRun, error) {
	if len(e.Payload) > CronObservationLimit {
		return FoldCronRun{}, fmt.Errorf("run observation exceeds byte limit")
	}
	var in CronRunObservation
	if err := json.Unmarshal(e.Payload, &in, json.RejectUnknownMembers(true)); err != nil {
		return FoldCronRun{}, err
	}
	value := in.Run()
	value.ID = 1
	value.ProjectID = 1
	record := CronRunExport(value)
	if err := ValidateCronRecord(&record); err != nil {
		return FoldCronRun{}, err
	}
	if !CronUID(in.ProjectUID) || in.ProjectUID != e.ProjectUID {
		return FoldCronRun{}, fmt.Errorf("run project identity mismatch")
	}
	clock := CronDefinitionHLC{Version: 1, PhysicalMS: e.HLCPhysicalMS, Counter: e.HLCCounter, OriginInstanceUID: e.OriginInstanceUID}
	winner := e.UID
	if e.Type == "cron.run.snapshot" {
		if in.ObservationHLC == nil || !CronUID(in.ObservationEventUID) {
			return FoldCronRun{}, fmt.Errorf("run snapshot requires original observation clock")
		}
		clock = *in.ObservationHLC
		winner = in.ObservationEventUID
	} else if in.ObservationHLC != nil || in.ObservationEventUID != "" {
		return FoldCronRun{}, fmt.Errorf("run observation cannot override envelope clock")
	}
	if err := clock.Validate(); err != nil {
		return FoldCronRun{}, err
	}
	value.ID = 0
	value.ProjectID = 0
	return FoldCronRun{CronRun: value, ProjectUID: in.ProjectUID, ObservationEventUID: winner, ObservationHLC: clock}, nil
}
func runObservationClock(v FoldCronRun) FoldClock {
	return FoldClock{HLCPhysicalMS: v.ObservationHLC.PhysicalMS, HLCCounter: v.ObservationHLC.Counter, OriginInstanceUID: v.ObservationHLC.OriginInstanceUID, EventUID: v.ObservationEventUID}
}

// SameCronRunIdentity reports whether two records describe the same run of the
// same definitions.
func SameCronRunIdentity(a, b CronRun) bool {
	return a.UID == b.UID && reflect.DeepEqual(a.JobUID, b.JobUID) && reflect.DeepEqual(a.DefinitionEventUID, b.DefinitionEventUID) && reflect.DeepEqual(a.WorkflowUID, b.WorkflowUID) && reflect.DeepEqual(a.WorkflowDefinitionEventUID, b.WorkflowDefinitionEventUID) && reflect.DeepEqual(a.OccurrenceKey, b.OccurrenceKey) && reflect.DeepEqual(a.IssueUID, b.IssueUID) && a.Actor == b.Actor && reflect.DeepEqual(a.Teammate, b.Teammate) && reflect.DeepEqual(a.ExecutorLabel, b.ExecutorLabel) && a.CreatedAt.Equal(b.CreatedAt)
}

// CronRunHistoryPredicateSQL selects run histories by a JSON array of run UIDs.
// Keep LIKE explicit so the planner can use the partial cron index.
func CronRunHistoryPredicateSQL(postgres bool) string {
	if postgres {
		return `type LIKE 'cron.%' AND type IN ('cron.run.observed','cron.run.snapshot') AND (payload::jsonb->>'uid') IN (SELECT jsonb_array_elements_text($2::jsonb))`
	}
	return `type LIKE 'cron.%' AND type IN ('cron.run.observed','cron.run.snapshot') AND json_extract(payload,'$.uid') IN (SELECT value FROM json_each($2))`
}

func (p *FoldProjection) applyCronRun(e FoldEvent) {
	value, err := ParseCronRunObservation(e)
	if err != nil {
		p.Warnings = append(p.Warnings, err.Error())
		return
	}
	current, exists := p.CronRuns[value.UID]
	if !exists || CompareClock(runObservationClock(value), runObservationClock(current)) > 0 {
		p.CronRuns[value.UID] = value
	}
}
