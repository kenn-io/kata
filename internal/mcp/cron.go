package mcpserver

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"slices"

	"github.com/google/jsonschema-go/jsonschema"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/authorname"
	"go.kenn.io/kata/internal/jsonutil"
	"go.kenn.io/kata/internal/uid"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// CronProjectInput selects one project inside the MCP startup scope.
type CronProjectInput struct {
	Project string `json:"project,omitempty" jsonschema:"Project name"`
}

// CronListInput includes reversible tombstones when requested.
type CronListInput struct {
	CronProjectInput
	IncludeDeleted bool `json:"include_deleted,omitempty"`
}

// CronIdentityInput selects an existing resource or a new UID for creation.
type CronIdentityInput struct {
	CronProjectInput
	UID string `json:"uid" jsonschema:"Existing UID or one from kata_cron_new_uid"`
}

// CronActionInput requires the caller's current definition event.
type CronActionInput struct {
	CronIdentityInput
	ExpectedEventUID string `json:"expected_event_uid" jsonschema:"Current definition_event_uid; stale values conflict without overwriting"`
}

// CronEnabledActionInput optionally guards a pause/resume with a known revision.
type CronEnabledActionInput struct {
	CronIdentityInput
	ExpectedEventUID string `json:"expected_event_uid,omitempty" jsonschema:"Optional current definition_event_uid; stale values conflict"`
}

// CronUIDOutput contains an identity without allocating any daemon state.
type CronUIDOutput struct {
	UID string `json:"uid"`
}

func registerCronTools(server *sdkmcp.Server, h toolHandlers) {
	registerCronValidationTools(server, h)
	registerCronWorkflowTools(server, h)
	registerCronProjectControlTools(server, h)
	registerCronRunTools(server, h)
	registerCronRequestTools(server, h)
	read := toolHints(true, false, false)
	addCronTool(server, "kata.cron_export", "Export cron bundle", "Export selected job and workflow definitions, including workflow dependencies, as a portable bundle.", read, h.cronExport)
	addCronTool(server, "kata.cron_import", "Import cron bundle", "Copy a bundle with deterministic UIDs, disabled jobs by default, optional issue mappings, dry_run and replace. Errors retain partial results.", toolHints(false, true, false), h.cronImport)
	addCronTool(server, "kata.cron_new_uid", "Generate cron UID", "Generate and retain a UID before the first create or observe call. Creates and reserves nothing; the UID is unbound until creation. Reuse it after a lost response.", nonIdempotent(toolHints(true, false, false)), h.cronNewUID)
	addCronTool(server, "kata.cron_capabilities", "Read cron capabilities", "Read the selected project's live cron capabilities under the configured daemon authority.", read, h.cronCapabilities)
	addCronTool(server, "kata.cron_runtimes", "List cron runtimes", "Read the selected daemon's local runtime observations and version warnings. These observations do not establish eligibility.", read, h.cronRuntimes)
	addCronTool(server, "kata.cron_jobs", "List cron jobs", "List native notification and adapter execution definitions; omit project to list across the startup scope and pass status to filter by each job's latest run. Execution jobs need an external adapter; listing launches no work.", read, h.cronJobs)
	addCronTool(server, "kata.cron_job_history", "Read cron job history", "Read locally retained job versions and optional exact field diffs.", read, h.cronJobHistory)
	addCronTool(server, "kata.cron_job", "Read cron job", "Read one retained job UID, including its current definition_event_uid and reversible tombstone.", read, h.cronJob)
	addCronTool(server, "kata.cron_job_dispatch", "Explain cron dispatch", "Read one job's live dispatch gate and local observations. Requires daemon API "+api.CronDispatchAPIMinVersion+". Observations reset on restart; observing_since marks when recording began, and a null last means no retained observation since then. Does not dispatch work.", read, h.cronJobDispatch)
	addCronTool(server, "kata.cron_job_inputs", "Resolve cron job inputs", "Read resolved declarations, fixed values, and launch errors for one job.", read, h.cronJobInputs)
	addCronTool(server, "kata.cron_job_create", "Create cron job", "Create a typed job with a caller-retained UID from kata_cron_new_uid. Native notification jobs use daemon delivery; execution jobs require an external adapter. Retry retains UID and daemon conflicts. Read kata_skills {\"name\":\"cron\"} first.", toolHints(false, false, false), h.cronJobCreate)
	addCronTool(server, "kata.cron_job_update", "Replace cron job", "Replace a complete definition using its current expected_event_uid. Native parent bindings cannot change. Never launches an execution adapter.", toolHints(false, true, false), h.cronJobUpdate)
	addCronTool(server, "kata.cron_job_delete", "Archive cron job", "Reversibly tombstone a cron definition using its current expected_event_uid.", toolHints(false, true, false), h.cronJobDelete)
	addCronTool(server, "kata.cron_job_pause", "Pause cron job", "Pause a job without replacing its definition. Optional expected_event_uid guards a known revision.", toolHints(false, false, false), h.cronJobPause)
	addCronTool(server, "kata.cron_job_resume", "Resume cron job", "Resume a job without replacing its definition. Native jobs with catchup all backfill missed children. Optional expected_event_uid guards a known revision.", toolHints(false, true, false), h.cronJobResume)
	addCronTool(server, "kata.cron_job_restore", "Restore cron job", "Restore a cron tombstone using its current expected_event_uid; preserves daemon dependency checks.", toolHints(false, false, false), h.cronJobRestore)
}
func (h toolHandlers) cronNewUID(context.Context, *sdkmcp.CallToolRequest, CronProjectInput) (*sdkmcp.CallToolResult, CronUIDOutput, error) {
	id, err := kataclient.NewCronUID()
	return successResult(), CronUIDOutput{UID: id}, err
}
func (h toolHandlers) cronCapabilities(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronProjectInput) (*sdkmcp.CallToolResult, generated.GetCronCapabilitiesResponse, error) {
	project, err := h.createTarget(ctx, in.Project)
	if err != nil {
		return nil, generated.GetCronCapabilitiesResponse{}, err
	}
	return cronResult(h.options.Client.GetCronCapabilities(ctx, &generated.GetCronCapabilitiesRequestOptions{PathParams: &generated.GetCronCapabilitiesPath{ProjectID: project.ID}}))
}
func (h toolHandlers) cronRuntimes(ctx context.Context, _ *sdkmcp.CallToolRequest, in CronProjectInput) (*sdkmcp.CallToolResult, generated.ListCronRuntimesResponse, error) {
	project, err := h.createTarget(ctx, in.Project)
	if err != nil {
		return nil, generated.ListCronRuntimesResponse{}, err
	}
	return cronResult(h.options.Client.ListCronRuntimes(ctx, &generated.ListCronRuntimesRequestOptions{PathParams: &generated.ListCronRuntimesPath{ProjectID: project.ID}}))
}
func cronResult[T any](value *T, err error) (*sdkmcp.CallToolResult, T, error) {
	if err != nil {
		var zero T
		return nil, zero, err
	}
	switch response := any(value).(type) {
	case *generated.RuntimeInventory:
		for i := range response.Runtimes {
			response.Runtimes[i].Actor = authorname.Display(response.Runtimes[i].Actor)
		}
	case *generated.CronJobResponseBody:
		response.Job.Author = authorname.Display(response.Job.Author)
		response.Job.UpdatedBy = displayOptional(response.Job.UpdatedBy)
		displayCronEvents(response.Events)
	case *generated.ShowCronJobResponseBody:
		response.Job.Author = authorname.Display(response.Job.Author)
		response.Job.UpdatedBy = displayOptional(response.Job.UpdatedBy)
		if response.LastRun != nil {
			response.LastRun.Actor = authorname.Display(response.LastRun.Actor)
		}
	case *generated.CronWorkflowResponseBody:
		response.Workflow.Author = authorname.Display(response.Workflow.Author)
		response.Workflow.UpdatedBy = displayOptional(response.Workflow.UpdatedBy)
		displayCronEvents(response.Events)
	case *generated.ListCronWorkflowsResponseBody:
		for i := range response.Workflows {
			response.Workflows[i].Author = authorname.Display(response.Workflows[i].Author)
			response.Workflows[i].UpdatedBy = displayOptional(response.Workflows[i].UpdatedBy)
		}
	case *generated.CronRunResponseBody:
		response.Run.Actor = authorname.Display(response.Run.Actor)
	case *generated.ObserveCronRunResponseBody:
		response.Run.Actor = authorname.Display(response.Run.Actor)
		displayCronEvents(response.Events)
	}
	return successResult(), *value, nil
}

func displayCronJobs(jobs []generated.CronJob) {
	for i := range jobs {
		jobs[i].Author = authorname.Display(jobs[i].Author)
		jobs[i].UpdatedBy = displayOptional(jobs[i].UpdatedBy)
	}
}

func displayCronLastRuns(runs map[string]generated.CronRun) {
	for id, run := range runs {
		run.Actor = authorname.Display(run.Actor)
		runs[id] = run
	}
}

// displayOptional formats a nullable actor and keeps null as null.
func displayOptional(actor *string) *string {
	if actor == nil {
		return nil
	}
	display := authorname.Display(*actor)
	return &display
}

func displayCronEvents(events []generated.Event) {
	for i := range events {
		events[i].Actor = authorname.Display(events[i].Actor)
	}
}
func cronUID(value string) (string, error) {
	value, ok := uid.Normalize(value)
	if !ok {
		return "", errors.New("cron UID must be a full ULID")
	}
	return value, nil
}
func cronExpected(value string) (string, error) {
	id, err := cronUID(value)
	if err != nil {
		return "", fmt.Errorf("expected_event_uid: %w", err)
	}
	return id, nil
}

// cronOutputSchema replaces generated wrappers with their wire schemas.
func cronOutputSchema[Out any](name string) *jsonschema.Schema {
	if name == "kata.cron_job_validate" || name == "kata.cron_workflow_validate" {
		schema, err := jsonschema.ForType(reflect.TypeFor[Out](), &jsonschema.ForOptions{
			TypeSchemas: map[reflect.Type]*jsonschema.Schema{
				reflect.TypeOf(generated.CronValidationResult{}.Definition): {
					Types:                []string{"null", "object"},
					AdditionalProperties: &jsonschema.Schema{},
					Description:          "Normalized definition object, or null when document validation fails",
				},
			},
		})
		if err != nil {
			panic(fmt.Errorf("infer MCP schema for %T: %w", *new(Out), err))
		}
		schema.Schema = "https://json-schema.org/draft/2020-12/schema"
		return schema
	}
	schema := schemaFor[Out]()
	if reflect.TypeFor[Out]() == reflect.TypeFor[generated.CronJobResponseBody]() {
		// Job mutation endpoints never accept include=delivery, so omit the
		// read-only delivery projection from their output schemas.
		if job := schema.Properties["job"]; job != nil {
			delete(job.Properties, "delivery")
		}
	}
	if name == "kata.cron_run_usage" {
		// Usage responses may gain fields independently of this client.
		sessions := schema.Properties["sessions"]
		if sessions == nil || sessions.Items == nil {
			panic("cron run usage output schema lacks sessions items")
		}
		schema.AdditionalProperties = &jsonschema.Schema{}
		sessions.Items.AdditionalProperties = &jsonschema.Schema{}
	}
	if name == "kata.cron_job_history" {
		versions := schema.Properties["versions"]
		if versions == nil || versions.Items == nil {
			panic("cron job history output schema lacks versions items")
		}
		versions.Items.Properties["definition"] = &jsonschema.Schema{
			Types: []string{"object", "null"}, AdditionalProperties: &jsonschema.Schema{},
		}
		versions.Items.Properties["changes"] = &jsonschema.Schema{
			Types: []string{"array", "null"},
			Items: &jsonschema.Schema{Type: "object", Properties: map[string]*jsonschema.Schema{
				"op": {Type: "string"}, "path": {Type: "string"},
				"before": {Description: "Value in the older version; absent when the field was added"},
				"after":  {Description: "Value in the newer version; absent when the field was removed"},
			}, Required: []string{"op", "path"}},
		}
	}
	if name == "kata.cron_job_inputs" {
		inputs := schema.Properties["inputs"]
		if inputs == nil || inputs.Items == nil {
			panic("cron job inputs output schema lacks inputs items")
		}
		inputs.Items.Properties["value"] = &jsonschema.Schema{Types: []string{"string", "integer", "boolean"}}
	}
	return schema
}

// Preserve the presence of an optional scalar even when its JSON value is empty.
var cronInputMarshalers = json.WithMarshalers(json.MarshalFunc(func(input generated.CronResolvedInput) ([]byte, error) {
	type plainInput generated.CronResolvedInput
	return json.Marshal(struct {
		plainInput
		Value *generated.CronResolvedInput_Value `json:"value,omitzero"`
	}{plainInput: plainInput(input), Value: input.Value})
}))

// addCronTool retains original JSON bytes across validation. The SDK's generic
// typed adapter re-marshals a float64 validation copy and rounds opaque options
// and exact int64 evidence. Validate separately, then decode the original.
func addCronTool[In, Out any](server *sdkmcp.Server, name, title, description string, hints *sdkmcp.ToolAnnotations, handler sdkmcp.ToolHandlerFor[In, Out], rawProperties ...string) {
	inputSchema, outputSchema := inputSchemaFor[In](name), cronOutputSchema[Out](name)
	// Generated response pointers infer a nullable root. MCP requires an
	// object outputSchema; handler failures return IsError instead.
	if len(outputSchema.Types) == 2 && slices.Contains(outputSchema.Types, "object") && slices.Contains(outputSchema.Types, "null") {
		outputSchema.Type = "object"
		outputSchema.Types = nil
	}
	resolved, err := inputSchema.Resolve(nil)
	if err != nil {
		panic(err)
	}
	server.AddTool(&sdkmcp.Tool{Name: publicToolName(name), Title: title, Description: description, Annotations: hints, InputSchema: inputSchema, OutputSchema: outputSchema}, func(ctx context.Context, req *sdkmcp.CallToolRequest) (*sdkmcp.CallToolResult, error) {
		failure := func(err error) (*sdkmcp.CallToolResult, error) {
			return &sdkmcp.CallToolResult{IsError: true, Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: err.Error()}}}, nil
		}
		raw := req.Params.Arguments
		if len(raw) == 0 {
			raw = jsontext.Value(`{}`)
		}
		validationRaw := raw
		if len(rawProperties) > 0 {
			// Unrestricted document fields are validated by the daemon. Exclude
			// them from the float64 schema copy so even 1e1000 reaches preflight.
			var fields map[string]jsontext.Value
			if err := json.Unmarshal(raw, &fields); err != nil {
				return failure(err)
			}
			for _, property := range rawProperties {
				if _, exists := fields[property]; exists {
					fields[property] = jsontext.Value(`null`)
				}
			}
			var err error
			validationRaw, err = json.Marshal(fields)
			if err != nil {
				return failure(err)
			}
		}
		var validation any
		if err := json.Unmarshal(validationRaw, &validation); err != nil {
			return failure(err)
		}
		if err := resolved.Validate(validation); err != nil {
			return failure(err)
		}
		var input In
		if err := json.Unmarshal(raw, &input, jsonutil.PreserveNumberLiterals()); err != nil {
			return failure(err)
		}
		result, output, err := handler(ctx, req, input)
		if err != nil {
			return failure(err)
		}
		if result != nil && result.StructuredContent != nil {
			return result, nil
		}
		var encoded []byte
		if name == "kata.cron_job_inputs" {
			// Generated optional scalar wrappers must retain an explicitly set empty string.
			encoded, err = json.Marshal(output, cronInputMarshalers)
		} else {
			encoded, err = json.Marshal(output)
		}
		if err != nil {
			return failure(err)
		}
		if result == nil {
			result = &sdkmcp.CallToolResult{}
		}
		result.StructuredContent = jsontext.Value(encoded)
		result.Content = []sdkmcp.Content{&sdkmcp.TextContent{Text: string(encoded)}}
		return result, nil
	})
}
