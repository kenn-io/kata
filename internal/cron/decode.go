package cron

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
)

// SupportedVersion reports whether this reader understands the definition.
func (j JobDefinition) SupportedVersion() bool { return j.Version == 1 }

// SupportedVersion reports whether this reader understands the definition.
func (f WorkflowDefinition) SupportedVersion() bool { return f.Version == 1 }

// DecodeJob strictly decodes a stored job document without applying the
// current validation rules. Stored rows and accepted events were validated
// when written; re-validating them on read would make one row that a later
// release's rules reject break listing, export and federation for its project.
func DecodeJob(input []byte) (JobDefinition, error) {
	var job JobDefinition
	err := decode(input, &job, DefinitionLimit)
	return job, err
}

// DecodeWorkflow reads historical documents but refuses unsupported versions
// and step kinds, including in stored rows.
func DecodeWorkflow(input []byte) (WorkflowDefinition, error) {
	var workflow WorkflowDefinition
	err := decode(input, &workflow, DefinitionLimit)
	if err != nil {
		return workflow, err
	}
	if err := CheckWorkflowRawSteps(input); err != nil {
		return workflow, err
	}
	return workflow, CheckWorkflowSupported(workflow)
}

// CheckWorkflowRawSteps checks exact JSON member presence and argv element types.
// Call it before typed decoding can discard nulls or explicitly empty members.
func CheckWorkflowRawSteps(input []byte) error {
	if jsontext.Value(input).Kind() == 'n' {
		return invalid("workflow definition must be an object")
	}
	var document struct {
		Steps jsontext.Value `json:"steps"`
	}
	if err := json.Unmarshal(input, &document); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if document.Steps.Kind() == 'n' {
		return invalid("workflow steps must be an array")
	}
	if len(document.Steps) == 0 {
		return nil
	}
	var steps []jsontext.Value
	if err := json.Unmarshal(document.Steps, &steps); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	for _, raw := range steps {
		if err := CheckWorkflowStepJSON(raw); err != nil {
			return err
		}
	}
	return nil
}

// CheckWorkflowStepJSON checks the raw argv shape of one workflow step.
func CheckWorkflowStepJSON(raw []byte) error {
	if jsontext.Value(raw).Kind() == 'n' {
		return invalid("workflow step must be an object")
	}
	var step map[string]jsontext.Value
	if err := json.Unmarshal(raw, &step); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	var kind string
	if rawKind, ok := step["kind"]; ok {
		if rawKind.Kind() == 'n' {
			return invalid("workflow step kind must be a string")
		}
		if err := json.Unmarshal(rawKind, &kind); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalid, err)
		}
	}
	argv, present := step["argv"]
	if kind != "argv" {
		if present {
			return invalid("argv member requires argv kind")
		}
		return nil
	}
	if _, ok := step["command"]; ok {
		return invalid("argv step cannot carry command")
	}
	if _, ok := step["prompt"]; ok {
		return invalid("argv step cannot carry prompt")
	}
	if !present || argv.Kind() != '[' {
		return invalid("argv step requires an array")
	}
	var items []jsontext.Value
	if err := json.Unmarshal(argv, &items); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	for _, item := range items {
		if item.Kind() != '"' {
			return invalid("argv elements must be strings")
		}
	}
	return nil
}

// DecodeHistoricalWorkflow accepts supported workflows and the bounded legacy
// shapes retained for owner history, without applying modern authoring rules.
func DecodeHistoricalWorkflow(input []byte) (WorkflowDefinition, error) {
	if workflow, err := DecodeWorkflow(input); err == nil {
		return workflow, nil
	}
	var workflow WorkflowDefinition
	if len(input) > DefinitionLimit {
		return workflow, invalid("document exceeds size limit")
	}
	if err := rejectWorkflowArgvMember(input); err != nil {
		return workflow, err
	}
	err := decode(input, &workflow, DefinitionLimit)
	return workflow, err
}

// The historical decoder accepted kind-only argv, but never the argv member
// on a non-argv step. Check raw presence because typed JSON can discard nulls.
func rejectWorkflowArgvMember(input []byte) error {
	var document struct {
		Steps []jsontext.Value `json:"steps"`
	}
	if err := json.Unmarshal(input, &document); err != nil {
		return err
	}
	for _, raw := range document.Steps {
		var step map[string]jsontext.Value
		if err := json.Unmarshal(raw, &step); err != nil {
			return err
		}
		kind := ""
		if rawKind, ok := step["kind"]; ok {
			_ = json.Unmarshal(rawKind, &kind)
		}
		if kind != "argv" {
			if _, exists := step["argv"]; exists {
				return invalid("argv member requires argv kind")
			}
		} else if _, exists := step["argv"]; exists {
			if err := CheckWorkflowStepJSON(raw); err != nil {
				return err
			}
		}
	}
	return nil
}

// Nulls decode to zero values, but cannot pass federation feature
// classification. Reject them before admitting historical event documents.
func checkWorkflowNullShapes(input []byte) error {
	if jsontext.Value(input).Kind() == 'n' {
		return invalid("workflow definition must be an object")
	}
	var document struct {
		Steps jsontext.Value `json:"steps"`
	}
	if err := json.Unmarshal(input, &document); err != nil {
		return err
	}
	if document.Steps.Kind() == 'n' {
		return invalid("workflow steps must be an array")
	}
	if len(document.Steps) == 0 {
		return nil
	}
	var steps []jsontext.Value
	if err := json.Unmarshal(document.Steps, &steps); err != nil {
		return err
	}
	for _, raw := range steps {
		if raw.Kind() == 'n' {
			return invalid("workflow step must be an object")
		}
		var step struct {
			Kind jsontext.Value `json:"kind"`
		}
		if err := json.Unmarshal(raw, &step); err != nil {
			return err
		}
		if step.Kind.Kind() == 'n' {
			return invalid("workflow step kind must be a string")
		}
	}
	return nil
}

// CheckWorkflowSupported enforces argv rules without revalidating historical
// authoring rules. It also applies to already-decoded backup records.
func CheckWorkflowSupported(workflow WorkflowDefinition) error {
	if workflow.Version != 1 {
		return invalid("workflow version is not supported")
	}
	for i, step := range workflow.Steps {
		if step.Kind != "argv" {
			if step.Argv != nil {
				return invalid("argv member requires argv kind")
			}
			if step.Kind != "command" && step.Kind != "prompt" {
				return invalid(fmt.Sprintf("step %d %q: unknown step kind", i+1, step.Key))
			}
			continue
		}
		if step.Command != "" || step.Prompt != "" || len(step.Argv) == 0 || step.Argv[0] == "" {
			return invalid("argv step requires a nonempty executable and no command or prompt")
		}
		for _, arg := range step.Argv {
			if strings.ContainsRune(arg, '\x00') {
				return invalid("argv elements cannot contain NUL")
			}
		}
	}
	return nil
}

// Normalize returns the document a typed write persists, retaining decoded
// values on validation failure and returning no document on decode failure.
func Normalize[T interface{ Validate() error }](raw []byte, decode func([]byte) (T, error)) (T, jsontext.Value, error) {
	var zero T
	if jsontext.Value(raw).Kind() != '{' {
		return zero, nil, invalid("definition must be a JSON object")
	}
	value, err := decode(raw)
	if err != nil {
		return zero, nil, err
	}
	normalized, err := json.Marshal(value)
	if err != nil {
		return value, nil, err
	}
	return value, normalized, value.Validate()
}

// DecodeJobRequest decodes a submitted job document whose raw size is bounded
// by the request body limit. Validate then bounds the re-encoded document, as a
// typed save does, so padding or escapes that shrink on re-encoding agree.
func DecodeJobRequest(input []byte) (JobDefinition, error) {
	var job JobDefinition
	err := decode(input, &job, RequestLimit)
	return job, err
}

// DecodeWorkflowRequest is DecodeJobRequest for workflow documents. It enforces
// the raw HTTP admission rules for null arrays and step shapes without relaxing
// strict document validation.
func DecodeWorkflowRequest(input []byte) (WorkflowDefinition, error) {
	var workflow WorkflowDefinition
	if err := decode(input, &workflow, RequestLimit); err != nil {
		return workflow, err
	}
	if err := checkWorkflowNullShapes(input); err != nil {
		return WorkflowDefinition{}, err
	}
	if err := checkWorkflowRequestNulls(input); err != nil {
		return WorkflowDefinition{}, err
	}
	return workflow, nil
}

// checkWorkflowRequestNulls rejects explicit null optional arrays that raw HTTP
// saves reject via internal/daemon/json.go (`rejectNullArrays`). Non-required
// scalar/map nulls (such as `retries: null` or `timeout_seconds: null`) are
// accepted and zeroed by Huma's validator on raw HTTP saves, while `options: null`
// is rejected by `validateOptions`. Stored-row readers keep using DecodeWorkflow
// without this gate.
func checkWorkflowRequestNulls(input []byte) error {
	var document struct {
		Steps []jsontext.Value `json:"steps"`
	}
	if err := json.Unmarshal(input, &document); err != nil {
		return err
	}
	for _, raw := range document.Steps {
		if raw.Kind() != '{' {
			continue
		}
		var step struct {
			After jsontext.Value `json:"after"`
		}
		if err := json.Unmarshal(raw, &step); err != nil {
			return err
		}
		if step.After.Kind() == 'n' {
			return invalid("workflow step after must be an array")
		}
	}
	return nil
}
