package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
)

// CronWorkflowArgvEventFeature is reserved for literal argument workflow steps.
// Recognizing a required format does not make this daemon a supported decoder;
// keep it out of SupportedEventFeatures until the complete contract is supported.
const CronWorkflowArgvEventFeature = "cron_workflow_argv_v1"

// ErrHeldWorkflowEvidence marks retained workflow history this daemon cannot
// read, which no peer advertisement can release. It counts as unsupported
// event features so every federation surface refuses it the same way.
var ErrHeldWorkflowEvidence error = heldWorkflowEvidenceError{}

type heldWorkflowEvidenceError struct{}

func (heldWorkflowEvidenceError) Error() string {
	return "unsupported event features: held workflow definition in retained history"
}

func (heldWorkflowEvidenceError) Is(target error) bool { return target == ErrUnsupportedEventFeatures }

// workflowDefinitionEvent derives membership from the declared event registry.
func workflowDefinitionEvent(kind string) bool {
	return isCronDefinitionEvent(kind) && strings.HasPrefix(kind, "cron.workflow.")
}

// Classify raw envelopes independently of typed decoding: an unsupported kind
// must be fenced even when its argument member is missing or malformed.
// A malformed workflow payload is invalid federation data, so relays can
// quarantine it instead of retrying an internal error.
func payloadHasArgvWorkflow(kind, payload string) (argv bool, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("%w: invalid workflow event payload: %v", ErrFederationIngestValidation, err)
		}
	}()
	if !workflowDefinitionEvent(kind) || payload == "" {
		return false, nil
	}
	var envelope struct {
		Definition jsontext.Value `json:"definition"`
	}
	if err := json.Unmarshal([]byte(payload), &envelope); err != nil {
		return false, err
	}
	if jsontext.Value(payload).Kind() != '{' {
		return false, fmt.Errorf("workflow event payload must be an object")
	}
	if len(envelope.Definition) == 0 {
		return false, nil
	}
	if envelope.Definition.Kind() != '{' {
		return false, fmt.Errorf("workflow definition must be an object")
	}
	var definition struct {
		Steps jsontext.Value `json:"steps"`
	}
	if err := json.Unmarshal(envelope.Definition, &definition); err != nil {
		return false, err
	}
	if len(definition.Steps) == 0 {
		return false, nil
	}
	if definition.Steps.Kind() != '[' {
		return false, fmt.Errorf("workflow steps must be an array")
	}
	var steps []jsontext.Value
	if err := json.Unmarshal(definition.Steps, &steps); err != nil {
		return false, err
	}
	for _, raw := range steps {
		if raw.Kind() != '{' {
			return false, fmt.Errorf("workflow step must be an object")
		}
		var step struct {
			Kind jsontext.Value `json:"kind"`
		}
		if err := json.Unmarshal(raw, &step); err != nil {
			return false, err
		}
		if len(step.Kind) == 0 {
			continue
		}
		if step.Kind.Kind() != '"' {
			return false, fmt.Errorf("workflow step kind must be a string")
		}
		var stepKind string
		if err := json.Unmarshal(step.Kind, &stepKind); err != nil {
			return false, err
		}
		argv = argv || stepKind == "argv"
	}
	return argv, nil
}

// projectWorkflowArgvRequired reports whether the project's retained workflow
// history, its definition events (tombstones included) or its stored rows,
// uses the reserved argv step kind. The LIKE filters keep decoding to
// candidates: an escaped name can hide "argv", so any escape is a candidate,
// and "null" catches the null shapes older daemons stored. History this
// daemon cannot classify is held evidence that no peer may receive.
func projectWorkflowArgvRequired(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, projectUID string) (bool, error) {
	rows, err := q.QueryContext(ctx, projectWorkflowHistorySQL(), projectUID)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	// Read every candidate: held history anywhere outranks argv elsewhere.
	argv := false
	for rows.Next() {
		var kind, payload string
		if err := rows.Scan(&kind, &payload); err != nil {
			return false, err
		}
		if kind == "projection" {
			kind, payload = "cron.workflow.snapshot", `{"definition":`+payload+`}`
		}
		found, err := payloadHasArgvWorkflow(kind, payload)
		if err != nil {
			return false, ErrHeldWorkflowEvidence
		}
		argv = argv || found
	}
	return argv, rows.Err()
}

// projectWorkflowHistorySQL selects a project's candidate workflow rows and
// definition events. The leading type LIKE 'cron.%' term matches the partial
// idx_events_project_cron, so a relay poll never reads ordinary history.
func projectWorkflowHistorySQL() string {
	return `SELECT 'projection',definition_json FROM cron_workflows WHERE project_id=(SELECT id FROM projects WHERE uid=$1) AND (` + workflowArgvCandidate("definition_json") + `)
UNION ALL SELECT type,payload FROM events WHERE project_id=(SELECT id FROM projects WHERE uid=$1) AND type LIKE 'cron.%' AND type IN (` + cronWorkflowEventTypesSQL() + `) AND (` + workflowArgvCandidate("payload") + `)`
}

// An explicit escape keeps backslash literal on both SQLite and PostgreSQL.
func workflowArgvCandidate(column string) string {
	return column + ` LIKE '%argv%' OR ` + column + ` LIKE '%null%' OR ` + column + ` LIKE '%\u%' ESCAPE '!'`
}
