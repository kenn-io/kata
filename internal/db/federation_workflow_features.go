package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
)

// CronWorkflowArgvEventFeature identifies support for literal argv workflow steps.
const CronWorkflowArgvEventFeature = "cron_workflow_argv_v1"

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

// projectWorkflowArgvRequired reports whether any stored workflow row for the
// project, including tombstones, uses the argv step kind. Escaped JSON rows
// are inspected alongside literal matches so held or escaped rows cannot skip
// negotiation.
func projectWorkflowArgvRequired(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, projectUID string) (bool, error) {
	const query = `SELECT w.definition_json FROM cron_workflows w JOIN projects p ON p.id=w.project_id WHERE p.uid=$1 AND (w.definition_json LIKE '%argv%' OR w.definition_json LIKE '%\u%' ESCAPE '!')`
	rows, err := q.QueryContext(ctx, query, projectUID)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return false, err
		}
		argv, err := payloadHasArgvWorkflow("cron.workflow.snapshot", `{"definition":`+raw+`}`)
		if err != nil {
			return false, err
		}
		if argv {
			return true, nil
		}
	}
	return false, rows.Err()
}
