package mcpserver

import (
	"context"
	"encoding/json/v2"
	"errors"
	"strings"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/pkg/client/generated"
)

// CronValidationInput leaves document rules to the daemon, including malformed
// definitions. No UID or mutation actor is allocated for validation.
type CronValidationInput struct {
	CronProjectInput
	UID              string `json:"uid,omitempty"`
	ExpectedEventUID string `json:"expected_event_uid,omitempty"`
	Name             string `json:"name,omitempty"`
	Definition       any    `json:"definition,omitempty" jsonschema:"Unsaved definition; malformed documents return staged validation errors"`
}

// CronJobValidationInput also selects a parent and hypothetical future instants.
type CronJobValidationInput struct {
	CronValidationInput
	ParentRef string `json:"parent_ref,omitempty"`
	Count     *int   `json:"count,omitempty" jsonschema:"Number of next fires, 1 through 100; defaults to 5"`
	From      string `json:"from,omitempty" jsonschema:"RFC3339 preview start; defaults to daemon now"`
}

func registerCronValidationTools(server *sdkmcp.Server, h toolHandlers) {
	read := toolHints(true, false, false)
	addCronTool(server, "kata.cron_job_validate", "Validate cron job", "Validate an unsaved job and preview hypothetical next fires without saving. Invalid definitions and revision conflicts return valid:false with staged errors. Reads the selected daemon's current state without forwarding.", read, h.cronJobValidate, "definition")
	addCronTool(server, "kata.cron_workflow_validate", "Validate cron workflow", "Validate an unsaved workflow without saving. Returns the normalized document and staged errors without requiring a mutation actor or allocating a UID.", read, h.cronWorkflowValidate, "definition")
}

func cronValidationBody(in CronValidationInput) (*generated.CronValidationBody, error) {
	if in.UID != "" {
		id, err := cronUID(in.UID)
		if err != nil {
			return nil, err
		}
		in.UID = id
	}
	if in.ExpectedEventUID != "" {
		expected, err := cronExpected(in.ExpectedEventUID)
		if err != nil {
			return nil, err
		}
		in.ExpectedEventUID = expected
	}
	raw, err := json.Marshal(in.Definition)
	if err != nil {
		return nil, err
	}
	body := &generated.CronValidationBody{Name: &in.Name, Definition: raw}
	if in.UID != "" {
		body.UID = &in.UID
	}
	if in.ExpectedEventUID != "" {
		body.ExpectedEventUID = &in.ExpectedEventUID
	}
	return body, nil
}

func cronValidationResult(value *generated.CronValidationResult, err error) (*sdkmcp.CallToolResult, *generated.CronValidationResult, error) {
	if err != nil {
		return nil, nil, err
	}
	if value == nil {
		return nil, nil, errors.New("missing cron validation response")
	}
	if err := mcpCronValidation(value); err != nil {
		return nil, nil, err
	}
	return successResult(), value, nil
}

// mcpCronValidation validates the daemon result for MCP. Some MCP clients decode
// structured numbers as float64. validateOptions rejects those same
// overflowing option values, so only a document-stage result can carry one;
// MCP returns its documented null definition there.
func mcpCronValidation(value *generated.CronValidationResult) error {
	if err := value.Validate(); err != nil {
		return err
	}
	if len(value.Definition) == 0 || json.Unmarshal(value.Definition, new(any)) == nil {
		return nil
	}
	if value.Valid || len(value.Errors) == 0 || value.Errors[0].Stage != "document" {
		return errors.New("cron validation definition is not representable in MCP")
	}
	value.Definition = nil
	return nil
}

func (h toolHandlers) requireCronValidateAPI(ctx context.Context) error {
	supported, err := h.daemonSupportsAPIVersion(ctx, api.CronValidateAPIVersion)
	if err != nil {
		return err
	}
	if !supported {
		return errors.New("cron validation requires daemon API " + api.CronValidateAPIVersion + " or newer; upgrade the daemon")
	}
	return nil
}

func (h toolHandlers) cronJobValidate(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronJobValidationInput) (*sdkmcp.CallToolResult, *generated.CronValidationResult, error) {
	if err := h.requireCronValidateAPI(ctx); err != nil {
		return nil, nil, err
	}
	project, err := h.createTarget(ctx, in.Project)
	if err != nil {
		return nil, nil, err
	}
	parentIncompatible := false
	if strings.TrimSpace(in.ParentRef) != "" {
		parent, err := h.cronIssueRef(ctx, project, "parent_ref", in.ParentRef)
		if err != nil {
			return nil, nil, err
		}
		definition, _ := in.Definition.(map[string]any)
		issue, ok := definition["issue"].(map[string]any)
		parentIncompatible = !ok
		if ok {
			if err := checkCronParentUID(issue["parent_uid"], parent); err != nil {
				return nil, nil, err
			}
			issue["parent_uid"] = parent
		}
	}
	body, err := cronValidationBody(in.CronValidationInput)
	if err != nil {
		return nil, nil, err
	}
	count := int64(5)
	if in.Count != nil {
		count = int64(*in.Count)
	}
	result, value, err := cronValidationResult(h.options.Client.ValidateCronJob(ctx, &generated.ValidateCronJobRequestOptions{PathParams: &generated.ValidateCronJobPath{ProjectID: project.ID}, Query: &generated.ValidateCronJobQuery{Count: &count, From: &in.From}, Body: body}))
	if err == nil && parentIncompatible && value.Valid {
		value.Valid, value.Schedule = false, nil
		value.Errors = []generated.CronValidationError{{Stage: "request", Code: "validation", Message: cronParentIssueRequired}}
	}
	return result, value, err
}

func (h toolHandlers) cronWorkflowValidate(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronValidationInput) (*sdkmcp.CallToolResult, *generated.CronValidationResult, error) {
	if err := h.requireCronValidateAPI(ctx); err != nil {
		return nil, nil, err
	}
	project, err := h.createTarget(ctx, in.Project)
	if err != nil {
		return nil, nil, err
	}
	// The MCP workflow create schema accepts null `steps[].after` (Go []string)
	// and omits it before calling the daemon; mirror that here while keeping
	// null `options` rejected to match create.
	if definition, ok := in.Definition.(map[string]any); ok {
		if steps, ok := definition["steps"].([]any); ok {
			for _, rawStep := range steps {
				if step, ok := rawStep.(map[string]any); ok {
					if v, exists := step["after"]; exists && v == nil {
						delete(step, "after")
					}
				}
			}
		}
	}
	body, err := cronValidationBody(in)
	if err != nil {
		return nil, nil, err
	}
	return cronValidationResult(h.options.Client.ValidateCronWorkflow(ctx, &generated.ValidateCronWorkflowRequestOptions{PathParams: &generated.ValidateCronWorkflowPath{ProjectID: project.ID}, Body: body}))
}
