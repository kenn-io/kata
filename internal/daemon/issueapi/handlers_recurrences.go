package issueapi

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/claimapi"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/metadata"
)

// registerRecurrencesHandlers installs the five recurrence CRUD routes.
func registerRecurrencesHandlers(humaAPI huma.API, cfg httpd.Config) {
	huma.Register(humaAPI, huma.Operation{
		OperationID:   "createRecurrence",
		Method:        "POST",
		Path:          "/api/v1/projects/{project_id}/recurrences",
		DefaultStatus: 201,
	}, createRecurrenceHandler(cfg))

	huma.Register(humaAPI, huma.Operation{
		OperationID: "listRecurrences",
		Method:      "GET",
		Path:        "/api/v1/projects/{project_id}/recurrences",
	}, listRecurrencesHandler(cfg))

	huma.Register(humaAPI, huma.Operation{
		OperationID: "showRecurrence",
		Method:      "GET",
		Path:        "/api/v1/projects/{project_id}/recurrences/{recurrence_uid}",
	}, showRecurrenceHandler(cfg))

	huma.Register(humaAPI, huma.Operation{
		OperationID: "patchRecurrence",
		Method:      "PATCH",
		Path:        "/api/v1/projects/{project_id}/recurrences/{recurrence_uid}",
	}, patchRecurrenceHandler(cfg))

	huma.Register(humaAPI, huma.Operation{
		OperationID:   "deleteRecurrence",
		Method:        "DELETE",
		Path:          "/api/v1/projects/{project_id}/recurrences/{recurrence_uid}",
		DefaultStatus: 204,
	}, deleteRecurrenceHandler(cfg))
}

// activeRecurrenceByUID returns a recurrence by UID only when both the
// recurrence and its parent project are not soft-deleted. All failure modes
// return 404 errors to keep parent-project archival invisible to clients.
func activeRecurrenceByUID(
	ctx context.Context, d db.Storage, projectID int64, recUID string,
) (db.Recurrence, error) {
	notFound := func() error {
		if _, mounted := ctx.Value(httpd.HostAccessStateContextKey{}).(*httpd.HostAccessState); mounted {
			return api.NewError(404, "not_found", "resource not found", "", nil)
		}
		return api.NewError(404, "not_found",
			fmt.Sprintf("recurrence %q not found", recUID), "", nil)
	}
	rec, err := d.GetRecurrenceByUID(ctx, recUID)
	if err != nil {
		return db.Recurrence{}, notFound()
	}
	if rec.DeletedAt != nil {
		return db.Recurrence{}, notFound()
	}
	if rec.ProjectID != projectID {
		if _, mounted := ctx.Value(httpd.HostAccessStateContextKey{}).(*httpd.HostAccessState); mounted {
			return db.Recurrence{}, notFound()
		}
		return db.Recurrence{}, api.NewError(404, "not_found",
			fmt.Sprintf("recurrence %q not in project %d", recUID, projectID), "", nil)
	}
	if _, err := httpd.ActiveProjectByID(ctx, d, projectID); err != nil {
		return db.Recurrence{}, err
	}
	return rec, nil
}

func recurrenceWriteError(err error) error {
	if errors.Is(err, db.ErrFederatedSpokeUnsupported) {
		return api.NewError(409, "federated_read_only", "repeating tasks are set up and changed on the project's owning hub",
			"If this issue already repeats on this computer, stop that first with kata schedule <ref> --repeat - here. Then set up the repeat on the project's owning hub with --daemon <hub-name>.", nil)
	}
	return httpd.FederationReadOnlyError(err)
}

func createRecurrenceHandler(cfg httpd.Config) func(context.Context, *api.CreateRecurrenceRequest) (*api.CreateRecurrenceResponse, error) {
	return func(ctx context.Context, in *api.CreateRecurrenceRequest) (*api.CreateRecurrenceResponse, error) {
		actor, err := httpd.AttributedActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		if metadata.HasNonNullAttachmentKeyJSON(jsontext.Value(in.Body.Template.Metadata)) {
			ctx, err = httpd.AuthorizeDocbankVaultReference(ctx, cfg.DB)
			if err != nil {
				return nil, err
			}
			if httpd.HostAccessGoverns(ctx) {
				ctx, err = httpd.AuthorizeHostProjectScope(ctx, []int64{in.ProjectID}, nil, true)
				if err != nil {
					return nil, err
				}
			}
		}
		if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		if err := rejectPriorityLabels(in.Body.Template.Labels, "remove the priority label from the issue or template and set the template priority"); err != nil {
			return nil, err
		}
		if in.Body.Timezone != "" && !metadata.PortableTimezone(in.Body.Timezone) {
			return nil, api.NewError(400, "validation",
				fmt.Sprintf("timezone %q depends on the daemon host; use an IANA time zone such as America/New_York or UTC", in.Body.Timezone), "", nil)
		}
		if err := validatePortableTemplate(in.Body.Template.Metadata, nil); err != nil {
			return nil, err
		}
		createInput := db.CreateRecurrenceIn{
			ProjectID: in.ProjectID,
			Actor:     actor,
			Rule:      in.Body.RRule,
			DTStart:   in.Body.DTStart,
			Timezone:  in.Body.Timezone,
			Template: db.RecurrenceTemplate{
				Title:    in.Body.Template.Title,
				Body:     in.Body.Template.Body,
				Owner:    in.Body.Template.Owner,
				Priority: in.Body.Template.Priority,
				Labels:   in.Body.Template.Labels,
				Metadata: jsontext.Value(in.Body.Template.Metadata),
			},
		}
		var ifMatchRev *int64
		if in.IfMatch != "" {
			if in.Body.InitialIssueRef == "" {
				return nil, api.NewError(400, "validation",
					"If-Match applies to the initial issue; it needs initial_issue_ref", "", nil)
			}
			rev, parseErr := httpd.ParseIfMatchRevision(in.IfMatch)
			if parseErr != nil {
				return nil, parseErr
			}
			ifMatchRev = &rev
		}
		var rec db.Recurrence
		var events []db.Event
		if in.Body.InitialIssueRef != "" {
			issue, resolveErr := httpd.ActiveIssueByRef(
				ctx, cfg.DB, in.ProjectID, in.Body.InitialIssueRef, db.IncludeDeletedNo)
			if resolveErr != nil {
				return nil, resolveErr
			}
			if issue.ProjectID != in.ProjectID {
				return nil, api.NewError(400, "validation",
					"initial_issue_ref must refer to an issue in the recurrence project", "", nil)
			}
			if claimErr := claimapi.RequireFederatedIssueClaim(ctx, cfg, in.ProjectID, issue, actor); claimErr != nil {
				return nil, claimErr
			}
			created, createErr := cfg.DB.CreateRecurrenceForIssue(ctx, db.CreateRecurrenceForIssueIn{
				IssueID: issue.ID, IfMatchRev: ifMatchRev, Recurrence: createInput,
			})
			if rce, ok := errors.AsType[*db.RevisionConflictError](createErr); ok {
				return nil, api.NewError(412, "revision_conflict",
					fmt.Sprintf("issue revision is %d", rce.CurrentRevision), "", nil)
			}
			if errors.Is(createErr, db.ErrNotFound) {
				return nil, api.NewError(404, "issue_not_found", "initial issue not found in the recurrence project", "", nil)
			}
			rec, events, err = created.Recurrence, created.Events, createErr
		} else {
			var event db.Event
			rec, event, err = cfg.DB.CreateRecurrence(ctx, createInput)
			if err == nil {
				events = []db.Event{event}
			}
		}
		if errors.Is(err, db.ErrLabelInvalid) || errors.Is(err, db.ErrInvalidRecurrence) {
			return nil, api.NewError(400, "validation", err.Error(), "", nil)
		}
		if errors.Is(err, db.ErrFederatedReadOnly) {
			return nil, recurrenceWriteError(err)
		}
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		cfg.Publish().Events(in.ProjectID, events)
		out := &api.CreateRecurrenceResponse{}
		out.Body.Recurrence = rec
		return out, nil
	}
}

func listRecurrencesHandler(cfg httpd.Config) func(context.Context, *api.ListRecurrencesRequest) (*api.ListRecurrencesResponse, error) {
	return func(ctx context.Context, in *api.ListRecurrencesRequest) (*api.ListRecurrencesResponse, error) {
		if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		list, err := cfg.DB.ListRecurrencesByProject(ctx, in.ProjectID)
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		if list == nil {
			list = []db.Recurrence{}
		}
		out := &api.ListRecurrencesResponse{}
		out.Body.Recurrences = list
		return out, nil
	}
}

func showRecurrenceHandler(cfg httpd.Config) func(context.Context, *api.ShowRecurrenceRequest) (*api.ShowRecurrenceResponse, error) {
	return func(ctx context.Context, in *api.ShowRecurrenceRequest) (*api.ShowRecurrenceResponse, error) {
		rec, err := activeRecurrenceByUID(ctx, cfg.DB, in.ProjectID, in.RecurrenceUID)
		if err != nil {
			return nil, err
		}
		out := &api.ShowRecurrenceResponse{}
		out.Body.Recurrence = rec
		return out, nil
	}
}

func patchRecurrenceHandler(cfg httpd.Config) func(context.Context, *api.PatchRecurrenceRequest) (*api.PatchRecurrenceResponse, error) {
	return func(ctx context.Context, in *api.PatchRecurrenceRequest) (*api.PatchRecurrenceResponse, error) {
		actor, err := httpd.AttributedActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		if in.Body.Template != nil && in.Body.Template.Metadata != nil &&
			metadata.HasNonNullAttachmentKeyJSON(jsontext.Value(*in.Body.Template.Metadata)) {
			ctx, err = httpd.AuthorizeDocbankVaultReference(ctx, cfg.DB)
			if err != nil {
				return nil, err
			}
			if httpd.HostAccessGoverns(ctx) {
				ctx, err = httpd.AuthorizeHostProjectScope(ctx, []int64{in.ProjectID}, nil, true)
				if err != nil {
					return nil, err
				}
			}
		}
		rev, err := httpd.ParseIfMatchRevision(in.IfMatch)
		if err != nil {
			return nil, err
		}
		rec, err := activeRecurrenceByUID(ctx, cfg.DB, in.ProjectID, in.RecurrenceUID)
		if err != nil {
			return nil, err
		}
		if in.Body.Timezone != nil && *in.Body.Timezone != "" && !metadata.PortableTimezone(*in.Body.Timezone) {
			// A future revision could become current before storage runs. Check
			// the read revision before granting the stored-zone exemption.
			if rev != rec.Revision {
				return nil, api.NewError(412, "revision_conflict",
					fmt.Sprintf("recurrence revision is %d", rec.Revision), "", nil)
			}
			if rec.Timezone != *in.Body.Timezone {
				return nil, api.NewError(400, "validation",
					fmt.Sprintf("timezone %q depends on the daemon host; use an IANA time zone such as America/New_York or UTC", *in.Body.Timezone), "", nil)
			}
		}
		update := db.RecurrenceUpdate{
			Rule:     in.Body.RRule,
			DTStart:  in.Body.DTStart,
			Timezone: in.Body.Timezone,
		}
		if in.Body.Template != nil {
			if rev != rec.Revision {
				return nil, api.NewError(412, "revision_conflict", fmt.Sprintf("recurrence revision is %d", rec.Revision), "", nil)
			}
			var labels []string
			if in.Body.Template.Labels != nil {
				labels = *in.Body.Template.Labels
			} else if err := json.Unmarshal([]byte(rec.TemplateLabels), &labels); err != nil {
				return nil, httpd.InternalAPIError(err)
			}
			if err := rejectPriorityLabels(labels, "remove the priority label from the issue or template and set the template priority"); err != nil {
				return nil, err
			}
			update.TemplateTitle = in.Body.Template.Title
			update.TemplateBody = in.Body.Template.Body
			update.TemplateOwner = in.Body.Template.Owner
			update.ClearTemplateOwner = in.Body.Template.ClearOwner
			update.TemplatePriority = in.Body.Template.Priority
			update.ClearTemplatePriority = in.Body.Template.ClearPriority
			update.TemplateLabels = in.Body.Template.Labels
			if in.Body.Template.Metadata != nil {
				if err := validatePortableTemplate([]byte(*in.Body.Template.Metadata), []byte(rec.TemplateMetadata)); err != nil {
					return nil, err
				}
			}
			update.TemplateMetadata = (*jsontext.Value)(in.Body.Template.Metadata)
		}
		res, err := cfg.DB.PatchRecurrence(ctx, db.PatchRecurrenceIn{
			RecurrenceID: rec.ID,
			IfMatchRev:   rev,
			Actor:        actor,
			Update:       update,
		})
		if rce, ok := errors.AsType[*db.RevisionConflictError](err); ok {
			return nil, api.NewError(412, "revision_conflict",
				fmt.Sprintf("recurrence revision is %d", rce.CurrentRevision), "", nil)
		}
		if errors.Is(err, db.ErrLabelInvalid) || errors.Is(err, db.ErrInvalidRecurrence) {
			return nil, api.NewError(400, "validation", err.Error(), "", nil)
		}
		if errors.Is(err, db.ErrFederatedSpokeUnsupported) {
			// The hub can't see this series, so changing it there would start a second one.
			return nil, api.NewError(409, "federated_read_only",
				"this repeat is held on this computer; stop it here first, then set it up on the project's owning hub",
				"Run kata schedule <ref> --repeat - here, then set up the repeat with --daemon <hub-name>.", nil)
		}
		if errors.Is(err, db.ErrFederatedReadOnly) {
			return nil, httpd.FederationReadOnlyError(err)
		}
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		out := &api.PatchRecurrenceResponse{}
		out.ETag = fmt.Sprintf(`"rev-%d"`, res.NewRevision)
		out.Body.Recurrence = res.Recurrence
		out.Body.Changed = res.Changed
		if res.Changed {
			cfg.Publish().Event(in.ProjectID, res.Event)
		}
		return out, nil
	}
}

func deleteRecurrenceHandler(cfg httpd.Config) func(context.Context, *api.DeleteRecurrenceRequest) (*api.DeleteRecurrenceResponse, error) {
	return func(ctx context.Context, in *api.DeleteRecurrenceRequest) (*api.DeleteRecurrenceResponse, error) {
		actor, err := httpd.AttributedActor(ctx, in.Actor)
		if err != nil {
			return nil, err
		}
		rev, err := httpd.ParseIfMatchRevision(in.IfMatch)
		if err != nil {
			return nil, err
		}
		rec, err := activeRecurrenceByUID(ctx, cfg.DB, in.ProjectID, in.RecurrenceUID)
		if err != nil {
			return nil, err
		}
		event, err := cfg.DB.SoftDeleteRecurrence(ctx, db.SoftDeleteRecurrenceIn{
			RecurrenceID: rec.ID, IfMatchRev: rev, Actor: actor,
		})
		if rce, ok := errors.AsType[*db.RevisionConflictError](err); ok {
			return nil, api.NewError(412, "revision_conflict",
				fmt.Sprintf("recurrence revision is %d", rce.CurrentRevision), "", nil)
		}
		if err != nil {
			if apiErr := httpd.FederationReadOnlyError(err); apiErr != nil {
				return nil, apiErr
			}
			return nil, httpd.InternalAPIError(err)
		}
		cfg.Publish().Event(in.ProjectID, event)
		return &api.DeleteRecurrenceResponse{}, nil
	}
}

func validatePortableTemplate(raw, previous []byte) error {
	var values, old map[string]jsontext.Value
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if err := json.Unmarshal(raw, &values); err != nil {
		return err
	}
	if len(previous) > 0 {
		if err := json.Unmarshal(previous, &old); err != nil {
			return err
		}
	}
	for key, value := range values {
		if err := metadata.ValidatePortableWrite(key, value); err != nil && !equalJSONStrings(value, old[key]) {
			return api.NewError(400, "invalid_metadata_value", err.Error(), "", nil)
		}
	}
	return nil
}
