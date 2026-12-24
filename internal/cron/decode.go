package cron

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
)

// SupportedVersion reports whether this reader understands the definition.
func (j JobDefinition) SupportedVersion() bool { return supportedVersion(int64(j.Version)) }

// SupportedVersion reports whether this reader understands the definition.
func (f WorkflowDefinition) SupportedVersion() bool { return supportedVersion(int64(f.Version)) }

func supportedVersion(version int64) bool { return version == 1 }

// HasArgvSteps reports whether the workflow contains any literal argv step.
func (f WorkflowDefinition) HasArgvSteps() bool {
	for _, step := range f.Steps {
		if step.Kind == "argv" {
			return true
		}
	}
	return false
}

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
	return decodeWorkflow(input, DefinitionLimit)
}

// DecodeWorkflow reads the API document in a bundle entry. The API can expand
// a historical definition, so the bundle limit applies instead of the stored limit.
func (entry BundleDefinition) DecodeWorkflow() (WorkflowDefinition, error) {
	return decodeWorkflow(entry.Definition, BundleLimit)
}

func decodeWorkflow(input []byte, limit int) (WorkflowDefinition, error) {
	var workflow WorkflowDefinition
	if err := decode(input, &workflow, limit); err != nil {
		return workflow, err
	}
	if err := CheckWorkflowNullShapes(input); err != nil {
		return workflow, err
	}
	return workflow, CheckWorkflowSupported(workflow)
}

// DecodeHistoricalWorkflow decodes the bounded shape accepted before the
// argv and null fences. It is only for retaining owner history, not execution.
func DecodeHistoricalWorkflow(input []byte) (WorkflowDefinition, error) {
	var workflow WorkflowDefinition
	err := decode(input, &workflow, DefinitionLimit)
	return workflow, err
}

// CheckWorkflowNullShapes rejects null workflow, steps, kind, and argv shapes
// before typed Go decoding can silently turn JSON nulls into zero values.
func CheckWorkflowNullShapes(input []byte) error {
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
			Argv jsontext.Value `json:"argv"`
		}
		if err := json.Unmarshal(raw, &step); err != nil {
			return err
		}
		if step.Kind.Kind() == 'n' {
			return invalid("workflow step kind must be a string")
		}
		if step.Argv.Kind() == 'n' {
			return invalid("workflow step argv must be an array")
		}
		if step.Argv.Kind() == '[' {
			var items []jsontext.Value
			if err := json.Unmarshal(step.Argv, &items); err != nil {
				return err
			}
			for _, item := range items {
				if item.Kind() == 'n' {
					return invalid("workflow step argv elements must be strings")
				}
			}
		}
	}
	return nil
}

// CheckWorkflowSupported rejects unsupported versions, kinds, and malformed
// argv step shapes without revalidating historical authoring rules. It also
// applies to decoded backups and retained tombstones.
func CheckWorkflowSupported(workflow WorkflowDefinition) error {
	if workflow.Version != 1 {
		return invalid("workflow version is not supported")
	}
	for _, step := range workflow.Steps {
		switch step.Kind {
		case "command", "prompt":
			if len(step.Argv) > 0 {
				return invalid("argv requires argv step kind")
			}
		case "argv":
			if err := validateArgvStep(step); err != nil {
				return err
			}
		default:
			return invalid("workflow step kind is not supported")
		}
	}
	return nil
}

func validateArgvStep(step WorkflowStep) error {
	if step.Command != "" || step.Prompt != "" {
		return invalid("argv step requires only argv")
	}
	if len(step.Argv) == 0 || step.Argv[0] == "" {
		return invalid("argv step requires a nonempty executable")
	}
	for _, arg := range step.Argv {
		if strings.ContainsRune(arg, '\x00') {
			return invalid("argv elements cannot contain NUL")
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
	if err := CheckWorkflowNullShapes(input); err != nil {
		return WorkflowDefinition{}, err
	}
	if err := checkWorkflowRequestNulls(input); err != nil {
		return WorkflowDefinition{}, err
	}
	return workflow, nil
}

// checkWorkflowRequestNulls rejects explicit null optional arrays that raw HTTP
// saves reject via internal/daemon/httpd/json.go (`rejectNullArrays`). Non-required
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
