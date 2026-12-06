package daemon

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
)

func registerCronDefinitionHandlers(h huma.API, cfg ServerConfig) {
	registerCronValidationHandlers(h, cfg)
	registerCronJobHandlers(h, cfg)
	registerCronWorkflowHandlers(h, cfg)
	registerCronVersionHandlers(h, cfg)
	registerCronControlHandlers(h, cfg)
	registerCronRequestHandlers(h, cfg)
}

func cronAPIError(ctx context.Context, cfg ServerConfig, err error, projectID int64, uid string, job bool, features ...string) error {
	if apiErr, ok := errors.AsType[*api.APIError](err); ok {
		return apiErr
	}
	switch {
	case errors.Is(err, db.ErrUnsupportedEventFeatures):
		return federationFeatureError(err)
	case errors.Is(err, db.ErrNotFound):
		return api.NewError(404, "not_found", "cron not found", "", nil)
	case errors.Is(err, cron.ErrInvalid):
		return api.NewError(400, "validation", err.Error(), "", nil)
	case errors.Is(err, db.ErrCronConflict):
		data := map[string]any{}
		if uid != "" {
			if job {
				if current, readErr := cfg.DB.CronJob(ctx, projectID, uid); readErr == nil {
					data["current"] = api.CronJobFrom(current)
				}
			} else {
				if current, readErr := cfg.DB.CronWorkflow(ctx, projectID, uid); readErr == nil && len(features) > 0 && requireWorkflowReadFeatures(features[0], current.Definition) == nil {
					data["current"] = api.CronWorkflowFrom(current)
				}
			}
		}
		return api.NewError(409, "cron_conflict", err.Error(), "refresh the current cron before retrying", data)
	case errors.Is(err, db.ErrFederatedReadOnly):
		return federationReadOnlyError(err)
	default:
		return internalAPIError(err)
	}
}

// cronJobResponse returns the job exactly as this request committed or read
// it, so a concurrent edit cannot put another writer's revision beside this
// request's events. The cutoff is read afterward; cutoffs only advance, so a
// later read never understates what applies to the job. Callers publish their
// events before this fallible read.
func cronJobResponse(ctx context.Context, cfg ServerConfig, projectID int64, job db.CronJob, events []db.Event) (*api.CronJobResponse, error) {
	project, err := cfg.DB.ProjectByID(ctx, projectID)
	if err != nil {
		return nil, cronAPIError(ctx, cfg, err, projectID, job.UID, true)
	}
	out := &api.CronJobResponse{}
	out.Body.Job = api.CronJobFrom(job)
	out.Body.Passover = api.CronPassoverFrom(db.CronPassoverFromMetadata(project.Metadata, job.UID))
	out.Body.Events = events
	return out, nil
}

// cronJobControlResponse reads the current definition and cutoff together.
func cronJobControlResponse(ctx context.Context, cfg ServerConfig, projectID int64, id string, events []db.Event) (*api.CronJobResponse, error) {
	read, err := cfg.DB.CronJobControlRead(ctx, projectID, id)
	if err != nil {
		return nil, cronAPIError(ctx, cfg, err, projectID, id, true)
	}
	out := &api.CronJobResponse{}
	out.Body.Job = api.CronJobFrom(read.Job)
	out.Body.Passover = api.CronPassoverFrom(read.Passover)
	out.Body.Events = events
	return out, nil
}

// checkCronLifecycleState refuses deleting a deleted definition or restoring
// a live one, either of which would otherwise emit a spurious event. The write
// that follows is a compare-and-swap on expected, so requiring the definition
// read here to be that version keeps this check atomic with the write.
func checkCronLifecycleState(current db.CronDefinition, expected string, deleting bool) error {
	if current.DefinitionEventUID != expected || deleting == (current.DeletedAt != nil) {
		return db.ErrCronConflict
	}
	return nil
}

// cronJobWriteContext preserves ordinary attribution while narrowing enrollment
// authority to direct project-scoped push credentials and their bound actor.
func cronJobWriteContext(ctx context.Context, cfg ServerConfig, projectID int64, authz, actor, operationID string) (context.Context, string, bool, error) {
	ctx, principal, err := resolveCapabilityPrincipal(ctx, cfg, projectID, authz,
		api.ClaimActionBody{Holder: actor}, federationTransportOperation(operationID), true, "push", false)
	if err != nil {
		return ctx, "", false, err
	}
	fed := principal.Federation
	if principal.Enrollment {
		if fed.ScopedProjectID != projectID || fed.RelayBindingUID != "" || fed.RelayProtocolVersion != 0 {
			return ctx, "", true, federationCredentialDenied()
		}
		if strings.TrimSpace(actor) != "" && strings.TrimSpace(actor) != fed.Actor {
			return ctx, "", true, federationCredentialDenied()
		}
		actor = fed.Actor
	}
	ctx = attachCronRootAttribution(ctx, cfg, principal)
	ctx, actor, err = cronWriteContext(ctx, actor)
	return ctx, actor, principal.Enrollment, err
}

// attachCronRootAttribution restores signing context for cron routes whose
// handler resolves credentials after the withRootAttribution middleware has
// already run. Enrollment push credentials, static tokens, and identity tokens
// bind no middleware principal on these self-authenticated routes, so without
// this the writes would commit without root receipts. An existing attribution
// from the middleware always wins.
func attachCronRootAttribution(ctx context.Context, cfg ServerConfig, principal claimPrincipal) context.Context {
	if cfg.RootSigning == nil {
		return ctx
	}
	if _, _, ok := db.RootAttributionFromContext(ctx); ok {
		return ctx
	}
	signer := cfg.RootSigning.Signer()
	switch {
	case principal.Enrollment && principal.Federation != nil:
		return db.WithRootAttribution(ctx, signer, principal.Federation.Actor)
	case principal.RequestPrincipal != nil && principal.RequestPrincipal.Actor != "":
		return db.WithRootAttribution(ctx, signer, principal.RequestPrincipal.Actor)
	case principal.OwnerAuthority:
		return db.WithOwnerRootAttribution(ctx, signer)
	}
	return ctx
}

func checkEnrollmentCronJob(ctx context.Context, cfg ServerConfig, projectID int64, id string, definition cron.JobDefinition) error {
	var current *db.CronJob
	if id != "" {
		value, err := cfg.DB.CronJob(ctx, projectID, id)
		switch {
		case err == nil && !cron.IsRecurringIssueJob(value.Definition):
			// Adapter ownership is final. A push enrollment can neither replace
			// an adapter job with a native definition nor discard the adapter
			// configuration irreversibly.
			return federationCredentialDenied()
		case err == nil:
			current = &value
		case errors.Is(err, db.ErrNotFound):
			// An unused caller-selected UID keeps creating.
		default:
			return cronAPIError(ctx, cfg, err, projectID, id, true)
		}
	}
	if cron.IsRecurringIssueJob(definition) {
		return nil
	}
	if current == nil {
		return federationCredentialDenied()
	}
	// A non-native submission may only retouch the existing native job; storage
	// rejects replacements that abandon native ownership.
	return nil
}

// cronInputWorkflow returns the retained row for event identity and a live
// definition only when it can supply input declarations.
func cronInputWorkflow(ctx context.Context, cfg ServerConfig, projectID int64, uid string) (*db.CronWorkflow, *cron.WorkflowDefinition, error) {
	w, err := cfg.DB.CronWorkflow(ctx, projectID, uid)
	if errors.Is(err, db.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if w.DeletedAt != nil {
		return &w, nil, nil
	}
	return &w, &w.Definition, nil
}

func registerCronJobHandlers(h huma.API, cfg ServerConfig) {
	path := "/api/v1/projects/{project_id}/cron/jobs"
	put := func(ctx context.Context, projectID int64, id string, body api.PutCronJobBody, deleted, enrollment, validate bool) (*api.CronJobResponse, error) {
		if enrollment {
			if err := checkEnrollmentCronJob(ctx, cfg, projectID, id, body.Definition.Native()); err != nil {
				return nil, err
			}
		}
		if _, err := activeProjectByID(ctx, cfg.DB, projectID); err != nil {
			return nil, err
		}
		if validate {
			definition := body.Definition.Native()
			disableOnly := false
			if id != "" && !definition.Enabled {
				current, err := cfg.DB.CronJob(ctx, projectID, id)
				if err != nil && !errors.Is(err, db.ErrNotFound) {
					return nil, cronAPIError(ctx, cfg, err, projectID, id, true)
				}
				if err == nil && current.DeletedAt == nil {
					disableOnly = db.IsDisableOnlyCronJobUpdate(current.Name, body.Name, current.Definition, definition)
					// This candidate stores the existing definition with Enabled false.
					// The store checks the expected event atomically, including stale retries.
				}
			}
			if !disableOnly {
				if err := cron.ValidateJobInputEligibility(definition); err != nil {
					return nil, cronAPIError(ctx, cfg, err, projectID, id, true)
				}
				var options []byte
				if definition.Action.WorkflowUID != "" && cron.HasFixedInputs(definition.Options) {
					_, workflow, err := cronInputWorkflow(ctx, cfg, projectID, definition.Action.WorkflowUID)
					if err != nil {
						return nil, cronAPIError(ctx, cfg, err, projectID, id, true)
					}
					if workflow != nil {
						options = workflow.Options
						if options == nil {
							options = []byte(`{}`)
						}
					}
				}
				if err := cron.ValidateInputs(definition.Options, definition.Action.WorkflowUID, options); err != nil {
					return nil, cronAPIError(ctx, cfg, err, projectID, id, true)
				}
			}
		}
		value, events, err := cfg.DB.PutCronJob(ctx, db.PutCronJob{ProjectID: projectID, UID: id, ExpectedEventUID: body.ExpectedEventUID, Name: body.Name, Definition: body.Definition.Native(), Actor: body.Actor, Deleted: deleted})
		if err != nil {
			return nil, cronAPIError(ctx, cfg, err, projectID, id, true)
		}

		cfg.Publish().Events(projectID, events)
		return cronJobResponse(ctx, cfg, projectID, value, events)
	}
	huma.Register(h, huma.Operation{OperationID: "createCronJob", Method: http.MethodPost, Path: path, DefaultStatus: 201}, func(ctx context.Context, in *api.CreateCronJobRequest) (*api.CronJobResponse, error) {
		ctx, actor, enrollment, err := cronJobWriteContext(ctx, cfg, in.ProjectID, in.Authorization, in.Body.Actor, "createCronJob")
		if err != nil {
			return nil, err
		}
		in.Body.Actor = actor
		if out, handled, err := forwardCronJob(ctx, cfg, in.ProjectID, "", http.MethodPost, "", &in.Body, nil, enrollment); handled {
			return out, err
		}
		return put(ctx, in.ProjectID, "", in.Body, false, enrollment, true)
	})
	huma.Register(h, huma.Operation{OperationID: "replaceCronJob", Method: http.MethodPut, Path: path + "/{cron_uid}"}, func(ctx context.Context, in *api.ReplaceCronJobRequest) (*api.CronJobResponse, error) {
		ctx, actor, enrollment, err := cronJobWriteContext(ctx, cfg, in.ProjectID, in.Authorization, in.Body.Actor, "replaceCronJob")
		if err != nil {
			return nil, err
		}
		in.Body.Actor = actor
		if out, handled, err := forwardCronJob(ctx, cfg, in.ProjectID, in.UID, http.MethodPut, "", &in.Body, nil, enrollment); handled {
			return out, err
		}
		return put(ctx, in.ProjectID, in.UID, in.Body, false, enrollment, true)
	})
	huma.Register(h, huma.Operation{OperationID: "showCronJob", Method: http.MethodGet, Path: path + "/{cron_uid}"}, func(ctx context.Context, in *api.CronDefinitionRequest) (*api.CronJobResponse, error) {
		if _, err := activeProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		return cronJobControlResponse(ctx, cfg, in.ProjectID, in.UID, nil)
	})
	huma.Register(h, huma.Operation{OperationID: "getCronJobInputs", Method: http.MethodGet, Path: path + "/{cron_uid}/inputs"}, func(ctx context.Context, in *api.CronDefinitionRequest) (*api.CronJobInputsResponse, error) {
		if _, err := activeProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		job, err := cfg.DB.CronJob(ctx, in.ProjectID, in.UID)
		if err != nil {
			return nil, cronAPIError(ctx, cfg, err, in.ProjectID, in.UID, true)
		}
		var workflow *cron.WorkflowDefinition
		out := &api.CronJobInputsResponse{}
		out.Body.JobUID = job.UID
		out.Body.DefinitionEventUID = job.DefinitionEventUID
		if job.Definition.Action.WorkflowUID != "" {
			w, live, err := cronInputWorkflow(ctx, cfg, in.ProjectID, job.Definition.Action.WorkflowUID)
			if err != nil {
				return nil, cronAPIError(ctx, cfg, err, in.ProjectID, job.Definition.Action.WorkflowUID, false)
			}
			out.Body.WorkflowUID = job.Definition.Action.WorkflowUID
			if w != nil {
				out.Body.WorkflowDefinitionEventUID = w.DefinitionEventUID
			}
			workflow = live
		}
		result := cron.ResolveInputs(job.Definition, workflow)
		out.Body.DeclaredBy = result.DeclaredBy
		out.Body.Inputs = make([]api.CronResolvedInput, 0, len(result.Inputs))
		for _, input := range result.Inputs {
			out.Body.Inputs = append(out.Body.Inputs, api.CronResolvedInput(input))
		}
		out.Body.Errors = result.Errors
		return out, nil
	})
	huma.Register(h, huma.Operation{OperationID: "listCronJobs", Method: http.MethodGet, Path: path}, func(ctx context.Context, in *api.ListCronDefinitionsRequest) (*api.ListCronJobsResponse, error) {
		project, err := activeProjectByID(ctx, cfg.DB, in.ProjectID)
		if err != nil {
			return nil, err
		}
		values, err := cfg.DB.ListCronJobControlReads(ctx, in.ProjectID, in.IncludeDeleted)
		if err != nil {
			return nil, cronAPIError(ctx, cfg, err, in.ProjectID, "", true)
		}
		out := &api.ListCronJobsResponse{}
		out.Body.ProjectPause = api.CronProjectPauseFromMetadata(project.Metadata)
		if out.Body.Controls, err = cronControls(ctx, cfg, in.ProjectID); err != nil {
			return nil, err
		}
		out.Body.Jobs = []api.CronJob{}
		out.Body.Passovers = map[string]*api.CronPassover{}
		for _, value := range values {
			out.Body.Jobs = append(out.Body.Jobs, api.CronJobFrom(value.Job))
			if value.Passover != nil {
				out.Body.Passovers[value.Job.UID] = api.CronPassoverFrom(value.Passover)
			}
		}
		return out, nil
	})
	for _, action := range []struct {
		name, method, suffix string
		deleted              bool
	}{{"archive", http.MethodDelete, "", true}, {"restore", http.MethodPost, "/restore", false}} {
		huma.Register(h, huma.Operation{OperationID: action.name + "CronJob", Method: action.method, Path: path + "/{cron_uid}" + action.suffix}, func(ctx context.Context, in *api.CronJobActionRequest) (*api.CronJobResponse, error) {
			ctx, actor, enrollment, err := cronJobWriteContext(ctx, cfg, in.ProjectID, in.Authorization, in.Body.Actor, action.name+"CronJob")
			if err != nil {
				return nil, err
			}
			if out, handled, err := forwardCronJob(ctx, cfg, in.ProjectID, in.UID, action.method, action.suffix, nil, &in.Body, enrollment); handled {
				return out, err
			}
			if _, err := activeProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
				return nil, err
			}
			value, err := cfg.DB.CronJob(ctx, in.ProjectID, in.UID)
			if err != nil {
				return nil, cronAPIError(ctx, cfg, err, in.ProjectID, in.UID, true)
			}
			if enrollment && !cron.IsRecurringIssueJob(value.Definition) {
				return nil, federationCredentialDenied()
			}
			if err := checkCronLifecycleState(value.CronDefinition, in.Body.ExpectedEventUID, action.deleted); err != nil {
				return nil, cronAPIError(ctx, cfg, err, in.ProjectID, in.UID, true)
			}
			return put(ctx, in.ProjectID, in.UID, api.PutCronJobBody{Actor: actor, Name: value.Name, Definition: api.CronJobDefinitionFrom(value.Definition), ExpectedEventUID: in.Body.ExpectedEventUID}, action.deleted, enrollment, false)
		})
	}
	registerCronJobEnabledHandlers(h, cfg, put)
}

func registerCronWorkflowHandlers(h huma.API, cfg ServerConfig) {
	path := "/api/v1/projects/{project_id}/cron/workflows"
	put := func(ctx context.Context, projectID int64, id string, body api.PutCronWorkflowBody, deleted bool, features string, validate bool) (*api.CronWorkflowResponse, error) {
		ctx, actor, err := cronWriteContext(ctx, body.Actor)
		if err != nil {
			return nil, err
		}
		if _, err := activeProjectByID(ctx, cfg.DB, projectID); err != nil {
			return nil, err
		}
		if validate {
			if err := cron.ValidateWorkflowInputs(body.Definition.Native().Options); err != nil {
				return nil, cronAPIError(ctx, cfg, err, projectID, id, false, features)
			}
		}
		value, event, err := cfg.DB.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: projectID, UID: id, ExpectedEventUID: body.ExpectedEventUID, Name: body.Name, Definition: body.Definition.Native(), Actor: actor, Deleted: deleted})
		if err != nil {
			return nil, cronAPIError(ctx, cfg, err, projectID, id, false, features)
		}
		events := []db.Event{event}
		cfg.Publish().Events(projectID, events)
		out := &api.CronWorkflowResponse{}
		out.Body.Workflow = api.CronWorkflowFrom(value)
		out.Body.Events = events
		return out, nil
	}
	huma.Register(h, huma.Operation{OperationID: "createCronWorkflow", Method: http.MethodPost, Path: path, DefaultStatus: 201}, func(ctx context.Context, in *api.CreateCronWorkflowRequest) (*api.CronWorkflowResponse, error) {
		if err := ensureAttributedWriteAllowed(ctx); err != nil {
			return nil, err
		}
		if err := decodeCronWorkflowBody(in.RawBody, &in.Body); err != nil {
			return nil, cronAPIError(ctx, cfg, err, in.ProjectID, "", false)
		}
		return put(ctx, in.ProjectID, "", in.Body, false, in.EventFeatures, true)
	})
	huma.Register(h, huma.Operation{OperationID: "replaceCronWorkflow", Method: http.MethodPut, Path: path + "/{cron_uid}"}, func(ctx context.Context, in *api.ReplaceCronWorkflowRequest) (*api.CronWorkflowResponse, error) {
		if err := ensureAttributedWriteAllowed(ctx); err != nil {
			return nil, err
		}
		if err := decodeCronWorkflowBody(in.RawBody, &in.Body); err != nil {
			return nil, cronAPIError(ctx, cfg, err, in.ProjectID, in.UID, false, in.EventFeatures)
		}
		return put(ctx, in.ProjectID, in.UID, in.Body, false, in.EventFeatures, true)
	})
	huma.Register(h, huma.Operation{OperationID: "showCronWorkflow", Method: http.MethodGet, Path: path + "/{cron_uid}"}, func(ctx context.Context, in *api.CronWorkflowReadRequest) (*api.CronWorkflowResponse, error) {
		if _, err := activeProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		value, err := cfg.DB.CronWorkflow(ctx, in.ProjectID, in.UID)
		if err != nil {
			return nil, cronAPIError(ctx, cfg, err, in.ProjectID, in.UID, false, in.EventFeatures)
		}
		if err := requireWorkflowReadFeatures(in.EventFeatures, value.Definition); err != nil {
			return nil, err
		}
		out := &api.CronWorkflowResponse{}
		out.Body.Workflow = api.CronWorkflowFrom(value)
		return out, nil
	})
	huma.Register(h, huma.Operation{OperationID: "listCronWorkflows", Method: http.MethodGet, Path: path}, func(ctx context.Context, in *api.ListCronWorkflowsRequest) (*api.ListCronWorkflowsResponse, error) {
		if _, err := activeProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		values, err := cfg.DB.ListCronWorkflows(ctx, db.CronList{ProjectID: in.ProjectID, IncludeDeleted: in.IncludeDeleted})
		if err != nil {
			return nil, cronAPIError(ctx, cfg, err, in.ProjectID, "", false)
		}
		out := &api.ListCronWorkflowsResponse{}
		out.Body.Workflows = []api.CronWorkflow{}
		for _, value := range values {
			if err := requireWorkflowReadFeatures(in.EventFeatures, value.Definition); err != nil {
				return nil, err
			}
			out.Body.Workflows = append(out.Body.Workflows, api.CronWorkflowFrom(value))
		}
		return out, nil
	})
	for _, action := range []struct {
		name, method, suffix string
		deleted              bool
	}{{"archive", http.MethodDelete, "", true}, {"restore", http.MethodPost, "/restore", false}} {
		huma.Register(h, huma.Operation{OperationID: action.name + "CronWorkflow", Method: action.method, Path: path + "/{cron_uid}" + action.suffix}, func(ctx context.Context, in *api.CronWorkflowActionRequest) (*api.CronWorkflowResponse, error) {
			if _, err := attributedActor(ctx, in.Body.Actor); err != nil {
				return nil, err
			}
			if _, err := activeProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
				return nil, err
			}
			value, err := cfg.DB.CronWorkflow(ctx, in.ProjectID, in.UID)
			if err != nil {
				return nil, cronAPIError(ctx, cfg, err, in.ProjectID, in.UID, false, in.EventFeatures)
			}
			if err := checkCronLifecycleState(value.CronDefinition, in.Body.ExpectedEventUID, action.deleted); err != nil {
				return nil, cronAPIError(ctx, cfg, err, in.ProjectID, in.UID, false, in.EventFeatures)
			}
			if err := requireWorkflowReadFeatures(in.EventFeatures, value.Definition); err != nil {
				return nil, err
			}
			return put(ctx, in.ProjectID, in.UID, api.PutCronWorkflowBody{Actor: in.Body.Actor, Name: value.Name, Definition: api.CronWorkflowDefinitionFrom(value.Definition), ExpectedEventUID: in.Body.ExpectedEventUID}, action.deleted, in.EventFeatures, false)
		})
	}
}

// Parse the original definition before typed input can erase member presence.
func decodeCronWorkflowBody(raw []byte, body *api.PutCronWorkflowBody) error {
	var envelope struct {
		Definition jsontext.Value `json:"definition"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return errors.Join(cron.ErrInvalid, err)
	}
	if err := envelope.Definition.Compact(); err != nil {
		return errors.Join(cron.ErrInvalid, err)
	}
	definition, err := cron.ParseWorkflow(envelope.Definition)
	if err != nil {
		return err
	}
	body.Definition = api.CronWorkflowDefinitionFrom(definition)
	return nil
}

func requireWorkflowReadFeatures(features string, definition cron.WorkflowDefinition) error {
	if err := db.RequireWorkflowFeatures(definition, features); err != nil {
		return federationFeatureError(err)
	}
	return nil
}
