package cronapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/replica"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

// Register adds the routes for cron jobs, runs, and runtimes.
func Register(humaAPI huma.API, _ *http.ServeMux, cfg httpd.Config) {
	registerCronDefinitionHandlers(humaAPI, cfg)
	registerCronRunHandlers(humaAPI, cfg)
	registerCronRuntimeHandlers(humaAPI, cfg)
}

func registerCronDefinitionHandlers(h huma.API, cfg httpd.Config) {
	registerCronValidationHandlers(h, cfg)
	registerCronAccessHandlers(h, cfg)
	registerCronJobHandlers(h, cfg)
	registerCronWorkflowHandlers(h, cfg)
	registerCronVersionHandlers(h, cfg)
	registerCronControlHandlers(h, cfg)
	registerCronRequestHandlers(h, cfg)
}

func cronAPIError(ctx context.Context, cfg httpd.Config, err error, projectID int64, uid string, job bool) error {
	if apiErr, ok := errors.AsType[*api.APIError](err); ok {
		return apiErr
	}
	switch {
	case errors.Is(err, db.ErrUnsupportedEventFeatures):
		return replica.FederationFeatureError(err)
	case errors.Is(err, db.ErrCronPermissionDenied):
		return httpd.CronPermissionAPIError(err, http.StatusForbidden)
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
				if current, readErr := cfg.DB.CronWorkflow(ctx, projectID, uid); readErr == nil {
					data["current"] = api.CronWorkflowFrom(current)
				}
			}
		}
		return api.NewError(409, "cron_conflict", err.Error(), "refresh the current cron before retrying", data)
	case errors.Is(err, db.ErrFederatedReadOnly):
		return httpd.FederationReadOnlyError(err)
	default:
		return httpd.InternalAPIError(err)
	}
}

// cronJobResponse returns the job exactly as this request committed or read
// it, so a concurrent edit cannot put another writer's revision beside this
// request's events. The cutoff is read afterward; cutoffs only advance, so a
// later read never understates what applies to the job. Callers publish their
// events before this fallible read.
func cronJobResponse(ctx context.Context, cfg httpd.Config, projectID int64, job db.CronJob, events []db.Event) (*api.CronJobResponse, error) {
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

// cronJobControlResponse reads the current definition, cutoff, and latest run
// together.
func cronJobControlResponse(ctx context.Context, cfg httpd.Config, projectID int64, id string) (*api.ShowCronJobResponse, error) {
	read, err := cfg.DB.CronJobControlRead(ctx, projectID, id)
	if err != nil {
		return nil, cronAPIError(ctx, cfg, err, projectID, id, true)
	}
	return cronJobReadResponse(read, httpd.DaemonObservationTime(cfg)), nil
}

func cronJobReadResponse(read db.CronJobControlRead, now time.Time) *api.ShowCronJobResponse {
	out := &api.ShowCronJobResponse{}
	out.Body.Job = api.CronJobFrom(read.Job)
	out.Body.Passover = api.CronPassoverFrom(read.Passover)
	out.Body.LastRun = (*api.CronLastRun)(cronLastRun(read.Job, read.LastRun, now))
	return out
}

// cronLastRun returns a read job's latest run with the staleness a run listing
// reports for it, or nil when the job never ran.
func cronLastRun(job db.CronJob, last *db.CronRunView, now time.Time) *api.CronRun {
	if last == nil {
		return nil
	}
	value := api.CronRunFrom(*last)
	value.Staleness = cron.Staleness(last.Status, last.UpdatedAt, job.Definition.TimeoutSeconds, now)
	return &value
}

func matchesCronJobStatus(statuses []string, last *db.CronRunView) bool {
	if len(statuses) == 0 {
		return true
	}
	status := "never_ran"
	if last != nil {
		status = last.Status
	}
	return slices.Contains(statuses, status)
}

// isInvalidStateDispatchReason reports reasons where ExplainRecurringCron
// returns a diagnostic gate alongside a non-nil validation error for stored
// job state rather than an internal storage/transaction failure.
func isInvalidStateDispatchReason(reason cron.DispatchReason) bool {
	switch reason {
	case cron.DispatchProgressInvalid, cron.DispatchPassoverInvalid, cron.DispatchScheduleInvalid, cron.DispatchRecipientInvalid:
		return true
	default:
		return false
	}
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
func cronJobWriteContext(ctx context.Context, cfg httpd.Config, projectID int64, authz, actor, operationID string) (context.Context, string, bool, error) {
	ctx, principal, err := httpd.ResolveCapabilityPrincipal(ctx, cfg, projectID, authz,
		api.ClaimActionBody{Holder: actor}, httpd.FederationTransportOperation(operationID), true, "push", false)
	if err != nil {
		return ctx, "", false, err
	}
	fed := principal.Federation
	if principal.Enrollment {
		if fed.ScopedProjectID != projectID || fed.RelayBindingUID != "" || fed.RelayProtocolVersion != 0 {
			return ctx, "", true, httpd.FederationCredentialDenied()
		}
		if strings.TrimSpace(actor) != "" && strings.TrimSpace(actor) != fed.Actor {
			return ctx, "", true, httpd.FederationCredentialDenied()
		}
		actor = fed.Actor
	}
	if principal.Enrollment {
		ctx = context.WithValue(ctx, httpd.CronAccessContextKey{}, db.CronAccessCheck{Actor: fed.Actor, Enforce: true})
	} else if principal.OwnerAuthority {
		ctx = context.WithValue(ctx, httpd.CronAccessContextKey{}, db.CronAccessCheck{})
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
func attachCronRootAttribution(ctx context.Context, cfg httpd.Config, principal httpd.ClaimPrincipal) context.Context {
	if cfg.RootSigning == nil {
		return ctx
	}
	if _, _, ok := feddb.RootAttributionFromContext(ctx); ok {
		return ctx
	}
	signer := cfg.RootSigning.Signer()
	switch {
	case principal.Enrollment && principal.Federation != nil:
		return feddb.WithRootAttribution(ctx, signer, principal.Federation.Actor)
	case principal.RequestPrincipal != nil && principal.RequestPrincipal.Actor != "":
		return feddb.WithRootAttribution(ctx, signer, principal.RequestPrincipal.Actor)
	case principal.OwnerAuthority:
		return feddb.WithOwnerRootAttribution(ctx, signer)
	}
	return ctx
}

func checkEnrollmentCronJob(ctx context.Context, cfg httpd.Config, projectID int64, id string, definition cron.JobDefinition) error {
	var current *db.CronJob
	if id != "" {
		value, err := cfg.DB.CronJob(ctx, projectID, id)
		switch {
		case err == nil && !cron.IsRecurringIssueJob(value.Definition):
			// Adapter ownership is final. A push enrollment can neither replace
			// an adapter job with a native definition nor discard the adapter
			// configuration irreversibly.
			return httpd.FederationCredentialDenied()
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
		return httpd.FederationCredentialDenied()
	}
	// A non-native submission may only retouch the existing native job; storage
	// rejects replacements that abandon native ownership.
	return nil
}

// cronInputWorkflow returns the retained row for event identity and a live
// definition only when it can supply input declarations.
func cronInputWorkflow(ctx context.Context, cfg httpd.Config, projectID int64, uid string) (*db.CronWorkflow, *cron.WorkflowDefinition, error) {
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

func registerCronJobHandlers(h huma.API, cfg httpd.Config) {
	path := "/api/v1/projects/{project_id}/cron/jobs"
	put := func(ctx context.Context, projectID int64, id string, body api.PutCronJobBody, deleted, enrollment, validate bool) (*api.CronJobResponse, error) {
		if enrollment {
			if err := checkEnrollmentCronJob(ctx, cfg, projectID, id, body.Definition.Native()); err != nil {
				return nil, err
			}
		}
		if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, projectID); err != nil {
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
		value, events, err := cfg.DB.PutCronJob(ctx, db.PutCronJob{Access: httpd.CronRequestAccess(ctx), ProjectID: projectID, UID: id, ExpectedEventUID: body.ExpectedEventUID, Name: body.Name, Definition: body.Definition.Native(), Actor: body.Actor, Deleted: deleted})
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
	huma.Register(h, huma.Operation{OperationID: "showCronJob", Method: http.MethodGet, Path: path + "/{cron_uid}"}, func(ctx context.Context, in *api.ShowCronJobRequest) (*api.ShowCronJobResponse, error) {
		if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		if httpd.IncludeContains(in.Include, "delivery") {
			ctx, err := httpd.AuthorizeHostProjectScope(ctx, nil, nil, true)
			if err != nil {
				return nil, err
			}
			now := httpd.DaemonObservationTime(cfg)
			rows, err := cfg.DB.RecurringCronDelivery(ctx, db.CronDeliveryQuery{ProjectID: in.ProjectID, JobUID: in.UID}, now)
			if err != nil {
				return nil, cronAPIError(ctx, cfg, err, in.ProjectID, in.UID, true)
			}
			out := cronJobReadResponse(rows[0].CronJobControlRead, now)
			out.Body.Job.Delivery = (*api.CronJobDelivery)(rows[0].Delivery)
			return out, nil
		}
		return cronJobControlResponse(ctx, cfg, in.ProjectID, in.UID)
	})
	huma.Register(h, huma.Operation{OperationID: "explainCronJobDispatch", Method: http.MethodGet, Path: path + "/{cron_uid}/dispatch"}, func(ctx context.Context, in *api.CronDefinitionRequest) (*api.CronDispatchResponse, error) {
		if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		in.UID = strings.ToUpper(strings.TrimSpace(in.UID))
		now := time.Now().UTC()
		gate, err := cfg.DB.ExplainRecurringCron(ctx, in.ProjectID, in.UID, now)
		if err != nil && !isInvalidStateDispatchReason(gate.Reason) {
			logger := cfg.Logger
			if logger == nil {
				logger = slog.Default()
			}
			logger.ErrorContext(ctx, "explain recurring cron dispatch", "project_id", in.ProjectID, "job_uid", in.UID, "err", err)
			return nil, api.NewError(http.StatusInternalServerError, "internal", "failed to evaluate recurring dispatch", "", nil)
		}
		if gate.Reason == cron.DispatchJobMissing || gate.Reason == cron.DispatchProjectUnavailable {
			return nil, cronAPIError(ctx, cfg, db.ErrNotFound, in.ProjectID, in.UID, true)
		}
		out := &api.CronDispatchResponse{Body: api.CronDispatchExplanation{JobUID: in.UID, EvaluatedAt: now, Gate: gate}}
		if cfg.CronRecorder != nil {
			since := cfg.CronRecorder.ObservingSince()
			out.Body.ObservingSince = &since
			if gate.Reason != cron.DispatchExternalAdapter {
				out.Body.Last, out.Body.LastNonIdle = cfg.CronRecorder.Last(in.ProjectID, in.UID)
			}
		}
		return out, nil
	})
	huma.Register(h, huma.Operation{OperationID: "getCronJobInputs", Method: http.MethodGet, Path: path + "/{cron_uid}/inputs"}, func(ctx context.Context, in *api.CronDefinitionRequest) (*api.CronJobInputsResponse, error) {
		if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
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
	huma.Register(h, huma.Operation{OperationID: "listCronJobs", Method: http.MethodGet, Path: path}, func(ctx context.Context, in *api.ListCronJobsRequest) (*api.ListCronJobsResponse, error) {
		project, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID)
		if err != nil {
			return nil, err
		}
		now := httpd.DaemonObservationTime(cfg)
		var rows []db.CronDeliveryJob
		if httpd.IncludeContains(in.Include, "delivery") {
			if ctx, err = httpd.AuthorizeHostProjectScope(ctx, nil, nil, true); err != nil {
				return nil, err
			}
			rows, err = cfg.DB.RecurringCronDelivery(ctx, db.CronDeliveryQuery{ProjectID: in.ProjectID, IncludeDeleted: in.IncludeDeleted}, now)
		} else {
			var values []db.CronJobControlRead
			values, err = cfg.DB.ListCronJobControlReads(ctx, in.ProjectID, in.IncludeDeleted)
			for _, value := range values {
				rows = append(rows, db.CronDeliveryJob{CronJobControlRead: value})
			}
		}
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
		out.Body.LastRuns = map[string]api.CronRun{}
		for _, row := range rows {
			if !matchesCronJobStatus(in.Statuses, row.LastRun) {
				continue
			}
			job := api.CronJobFrom(row.Job)
			job.Delivery = (*api.CronJobDelivery)(row.Delivery)
			out.Body.Jobs = append(out.Body.Jobs, job)
			if row.Passover != nil {
				out.Body.Passovers[row.Job.UID] = api.CronPassoverFrom(row.Passover)
			}
			if last := cronLastRun(row.Job, row.LastRun, now); last != nil {
				out.Body.LastRuns[row.Job.UID] = *last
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
			if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
				return nil, err
			}
			value, err := cfg.DB.CronJob(ctx, in.ProjectID, in.UID)
			if err != nil {
				return nil, cronAPIError(ctx, cfg, err, in.ProjectID, in.UID, true)
			}
			if enrollment && !cron.IsRecurringIssueJob(value.Definition) {
				return nil, httpd.FederationCredentialDenied()
			}
			if err := checkCronLifecycleState(value.CronDefinition, in.Body.ExpectedEventUID, action.deleted); err != nil {
				return nil, cronAPIError(ctx, cfg, err, in.ProjectID, in.UID, true)
			}
			return put(ctx, in.ProjectID, in.UID, api.PutCronJobBody{Actor: actor, Name: value.Name, Definition: api.CronJobDefinitionFrom(value.Definition), ExpectedEventUID: in.Body.ExpectedEventUID}, action.deleted, enrollment, false)
		})
	}
	registerCronJobEnabledHandlers(h, cfg, put)
}

func registerCronWorkflowHandlers(h huma.API, cfg httpd.Config) {
	path := "/api/v1/projects/{project_id}/cron/workflows"
	put := func(ctx context.Context, projectID int64, id string, body api.PutCronWorkflowBody, deleted, validate bool) (*api.CronWorkflowResponse, error) {
		ctx, actor, err := cronWriteContext(ctx, body.Actor)
		if err != nil {
			return nil, err
		}
		if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, projectID); err != nil {
			return nil, err
		}
		definition := body.Definition.Native()
		if validate {
			if err := definition.Validate(); err != nil {
				return nil, cronAPIError(ctx, cfg, err, projectID, id, false)
			}
			if err := cron.ValidateWorkflowInputs(definition.Options); err != nil {
				return nil, cronAPIError(ctx, cfg, err, projectID, id, false)
			}
		}
		if definition.HasArgvSteps() {
			var release func()
			ctx, release, err = admitCronWorkflowArgv(ctx, cfg, projectID)
			if err != nil {
				return nil, err
			}
			defer release()
		}
		value, event, err := cfg.DB.PutCronWorkflow(ctx, db.PutCronWorkflow{Access: httpd.CronRequestAccess(ctx), ProjectID: projectID, UID: id, ExpectedEventUID: body.ExpectedEventUID, Name: body.Name, Definition: definition, Actor: actor, Deleted: deleted})
		if err != nil {
			return nil, cronAPIError(ctx, cfg, err, projectID, id, false)
		}
		events := []db.Event{event}
		cfg.Publish().Events(projectID, events)
		out := &api.CronWorkflowResponse{}
		out.Body.Workflow = api.CronWorkflowFrom(value)
		out.Body.Events = events
		return out, nil
	}
	huma.Register(h, huma.Operation{OperationID: "createCronWorkflow", Method: http.MethodPost, Path: path, DefaultStatus: 201}, func(ctx context.Context, in *api.CreateCronWorkflowRequest) (*api.CronWorkflowResponse, error) {
		return put(ctx, in.ProjectID, "", in.Body, false, true)
	})
	huma.Register(h, huma.Operation{OperationID: "replaceCronWorkflow", Method: http.MethodPut, Path: path + "/{cron_uid}"}, func(ctx context.Context, in *api.ReplaceCronWorkflowRequest) (*api.CronWorkflowResponse, error) {
		return put(ctx, in.ProjectID, in.UID, in.Body, false, true)
	})
	huma.Register(h, huma.Operation{OperationID: "showCronWorkflow", Method: http.MethodGet, Path: path + "/{cron_uid}"}, func(ctx context.Context, in *api.CronDefinitionRequest) (*api.CronWorkflowResponse, error) {
		if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		value, err := cfg.DB.CronWorkflow(ctx, in.ProjectID, in.UID)
		if err != nil {
			return nil, cronAPIError(ctx, cfg, err, in.ProjectID, in.UID, false)
		}
		out := &api.CronWorkflowResponse{}
		out.Body.Workflow = api.CronWorkflowFrom(value)
		return out, nil
	})
	huma.Register(h, huma.Operation{OperationID: "listCronWorkflows", Method: http.MethodGet, Path: path}, func(ctx context.Context, in *api.ListCronDefinitionsRequest) (*api.ListCronWorkflowsResponse, error) {
		if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		catalog, err := cfg.DB.ListCronWorkflowCatalog(ctx, db.CronList{ProjectID: in.ProjectID, IncludeDeleted: in.IncludeDeleted})
		if err != nil {
			return nil, cronAPIError(ctx, cfg, err, in.ProjectID, "", false)
		}
		out := &api.ListCronWorkflowsResponse{}
		out.Body.Workflows = []api.CronWorkflow{}
		out.Body.HeldWorkflowUIDs = catalog.HeldUIDs
		for _, value := range catalog.Workflows {
			out.Body.Workflows = append(out.Body.Workflows, api.CronWorkflowFrom(value))
		}
		return out, nil
	})
	for _, action := range []struct {
		name, method, suffix string
		deleted              bool
	}{{"archive", http.MethodDelete, "", true}, {"restore", http.MethodPost, "/restore", false}} {
		huma.Register(h, huma.Operation{OperationID: action.name + "CronWorkflow", Method: action.method, Path: path + "/{cron_uid}" + action.suffix}, func(ctx context.Context, in *api.CronDefinitionActionRequest) (*api.CronWorkflowResponse, error) {
			if _, err := httpd.AttributedActor(ctx, in.Body.Actor); err != nil {
				return nil, err
			}
			if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
				return nil, err
			}
			value, err := cfg.DB.CronWorkflow(ctx, in.ProjectID, in.UID)
			if err != nil {
				return nil, cronAPIError(ctx, cfg, err, in.ProjectID, in.UID, false)
			}
			if err := checkCronLifecycleState(value.CronDefinition, in.Body.ExpectedEventUID, action.deleted); err != nil {
				return nil, cronAPIError(ctx, cfg, err, in.ProjectID, in.UID, false)
			}
			return put(ctx, in.ProjectID, in.UID, api.PutCronWorkflowBody{Actor: in.Body.Actor, Name: value.Name, Definition: api.CronWorkflowDefinitionFrom(value.Definition), ExpectedEventUID: in.Body.ExpectedEventUID}, action.deleted, false)
		})
	}
}
