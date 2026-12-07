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

// classifyRetainedWorkflow decides what a retained workflow definition event
// needs before it may leave this daemon. Argv steps read as ordinary command
// steps; if the definition then decodes, only the argv feature is required.
// Anything else this version cannot decode, such as a later definition
// version, an unknown step kind or a null shape, is held evidence.
func classifyRetainedWorkflow(kind, payload string) (argv bool, err error) {
	if !workflowDefinitionEvent(kind) {
		return false, nil
	}
	argv, err = payloadHasArgvWorkflow(kind, payload)
	if err != nil {
		return false, ErrHeldWorkflowEvidence
	}
	if argv {
		if payload, err = argvStepsAsCommands(payload); err != nil {
			return false, ErrHeldWorkflowEvidence
		}
	}
	if representableWorkflowEvent("", kind, payload) != nil {
		return false, ErrHeldWorkflowEvidence
	}
	return argv, nil
}

// argvStepsAsCommands rewrites each argv step as a command step so the rest
// of the definition can be checked by this version's decoder.
func argvStepsAsCommands(payload string) (string, error) {
	var event, definition map[string]jsontext.Value
	if err := json.Unmarshal([]byte(payload), &event); err != nil || event == nil {
		return "", fmt.Errorf("workflow event payload must be an object: %w", err)
	}
	if err := json.Unmarshal(event["definition"], &definition); err != nil || definition == nil {
		return "", fmt.Errorf("workflow definition must be an object: %w", err)
	}
	var steps []map[string]jsontext.Value
	if err := json.Unmarshal(definition["steps"], &steps); err != nil {
		return "", err
	}
	for _, step := range steps {
		if step == nil {
			return "", fmt.Errorf("workflow step must be an object")
		}
		var kind string
		if err := json.Unmarshal(step["kind"], &kind); err != nil {
			return "", err
		}
		if kind == "argv" {
			delete(step, "argv")
			step["kind"], step["command"] = jsontext.Value(`"command"`), jsontext.Value(`"argv"`)
		}
	}
	var err error
	if definition["steps"], err = json.Marshal(steps); err != nil {
		return "", err
	}
	if event["definition"], err = json.Marshal(definition); err != nil {
		return "", err
	}
	encoded, err := json.Marshal(event)
	return string(encoded), err
}

// projectWorkflowArgvRequired reports whether the project's retained workflow
// history, its definition events (tombstones included) or its stored rows,
// uses the reserved argv step kind. Every definition is decoded, because a
// later version or unknown step kind leaves no textual marker; history this
// daemon cannot decode is held evidence that no peer may receive.
func projectWorkflowArgvRequired(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, projectUID string) (bool, error) {
	rows, err := q.QueryContext(ctx, projectWorkflowHistorySQL(), projectUID)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	// Read every row: held history anywhere outranks argv elsewhere.
	argv := false
	for rows.Next() {
		var kind, payload string
		if err := rows.Scan(&kind, &payload); err != nil {
			return false, err
		}
		if kind == "projection" {
			kind, payload = "cron.workflow.snapshot", `{"definition":`+payload+`}`
		}
		found, err := classifyRetainedWorkflow(kind, payload)
		if err != nil {
			return false, err
		}
		argv = argv || found
	}
	return argv, rows.Err()
}

// projectWorkflowHistorySQL selects every workflow row and definition event of
// a project. The leading type LIKE 'cron.%' term matches the partial cron event
// indexes, so a relay poll never reads ordinary history.
func projectWorkflowHistorySQL() string {
	return `SELECT 'projection',definition_json FROM cron_workflows WHERE project_id=(SELECT id FROM projects WHERE uid=$1)
UNION ALL SELECT type,payload FROM events WHERE project_id=(SELECT id FROM projects WHERE uid=$1) AND type LIKE 'cron.%' AND type IN (` + cronWorkflowEventTypesSQL() + `)`
}
