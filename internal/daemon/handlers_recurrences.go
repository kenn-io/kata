package daemon

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

// registerRecurrencesHandlers installs the five recurrence CRUD routes.
func registerRecurrencesHandlers(humaAPI huma.API, cfg ServerConfig) {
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

// parseIfMatchRevision parses an If-Match header in the form `"rev-N"`
// (quoted ETag, where N is the revision integer) and returns N.
// Returns an api.NewError(400, ...) if the value is missing or malformed.
func parseIfMatchRevision(raw string) (int64, error) {
	if raw == "" {
		return 0, api.NewError(400, "validation", "If-Match header required", "", nil)
	}
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return 0, api.NewError(400, "validation", "If-Match must be a quoted ETag", "", nil)
	}
	inner := raw[1 : len(raw)-1]
	if !strings.HasPrefix(inner, "rev-") {
		return 0, api.NewError(400, "validation", "If-Match must be of the form rev-N", "", nil)
	}
	n, err := strconv.ParseInt(inner[len("rev-"):], 10, 64)
	if err != nil {
		return 0, api.NewError(400, "validation", "If-Match revision is not a valid integer", "", nil)
	}
	return n, nil
}

// activeRecurrenceByUID returns a recurrence by UID only when both the
// recurrence and its parent project are not soft-deleted. All failure modes
// return 404 errors to keep parent-project archival invisible to clients.
func activeRecurrenceByUID(
	ctx context.Context, d db.Storage, projectID int64, recUID string,
) (db.Recurrence, error) {
	notFound := func() error {
		if _, mounted := ctx.Value(hostAccessStateContextKey{}).(*hostAccessState); mounted {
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
		if _, mounted := ctx.Value(hostAccessStateContextKey{}).(*hostAccessState); mounted {
			return db.Recurrence{}, notFound()
		}
		return db.Recurrence{}, api.NewError(404, "not_found",
			fmt.Sprintf("recurrence %q not in project %d", recUID, projectID), "", nil)
	}
	if _, err := activeProjectByID(ctx, d, projectID); err != nil {
		return db.Recurrence{}, err
	}
	return rec, nil
}

func createRecurrenceHandler(cfg ServerConfig) func(context.Context, *api.CreateRecurrenceRequest) (*api.CreateRecurrenceResponse, error) {
	return func(ctx context.Context, in *api.CreateRecurrenceRequest) (*api.CreateRecurrenceResponse, error) {
		actor, err := attributedActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		if _, err := activeProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		if err := rejectPriorityLabels(in.Body.Template.Labels, "remove the priority label from the issue or template and set the template priority"); err != nil {
			return nil, err
		}
		// A repeat that names no zone takes the daemon default, then the
		// caller's own zone, then UTC.
		timezone := cmp.Or(in.Body.Timezone, cfg.defaultTimezone(), in.Body.FallbackTimezone, "UTC")
		if timezone == "Local" {
			return nil, api.NewError(400, "validation",
				"timezone: Local depends on the daemon host; use an IANA time zone such as America/New_York or UTC", "", nil)
		}
		createInput := db.CreateRecurrenceIn{
			ProjectID: in.ProjectID,
			Actor:     actor,
			Rule:      in.Body.RRule,
			DTStart:   in.Body.DTStart,
			Timezone:  timezone,
			Template: db.RecurrenceTemplate{
				Title:    in.Body.Template.Title,
				Body:     in.Body.Template.Body,
				Owner:    in.Body.Template.Owner,
				Priority: in.Body.Template.Priority,
				Labels:   in.Body.Template.Labels,
				Metadata: jsontext.Value(in.Body.Template.Metadata),
			},
		}
		if in.Body.Timezone == "" {
			fallback := cmp.Or(in.Body.FallbackTimezone, "UTC")
			if fallback == "Local" {
				return nil, api.NewError(400, "validation", "fallback_timezone: use an IANA time zone", "", nil)
			}
			if _, err := db.ValidateRecurrenceCore(in.Body.RRule, in.Body.DTStart, fallback); err != nil {
				return nil, api.NewError(400, "validation", err.Error(), "", nil)
			}
			createInput.FallbackTimezone = &fallback
		}
		var ifMatchRev *int64
		if in.IfMatch != "" {
			if in.Body.InitialIssueRef == "" {
				return nil, api.NewError(400, "validation",
					"If-Match applies to the initial issue; it needs initial_issue_ref", "", nil)
			}
			rev, parseErr := parseIfMatchRevision(in.IfMatch)
			if parseErr != nil {
				return nil, parseErr
			}
			ifMatchRev = &rev
		}
		var rec db.Recurrence
		var events []db.Event
		if in.Body.InitialIssueRef != "" {
			issue, resolveErr := activeIssueByRef(
				ctx, cfg.DB, in.ProjectID, in.Body.InitialIssueRef, db.IncludeDeletedNo)
			if resolveErr != nil {
				return nil, resolveErr
			}
			if issue.ProjectID != in.ProjectID {
				return nil, api.NewError(400, "validation",
					"initial_issue_ref must refer to an issue in the recurrence project", "", nil)
			}
			if claimErr := requireFederatedIssueClaim(ctx, cfg, in.ProjectID, issue, actor); claimErr != nil {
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
			return nil, federationReadOnlyError(err)
		}
		if err != nil {
			return nil, internalAPIError(err)
		}
		cfg.Publish().Events(in.ProjectID, events)
		out := &api.CreateRecurrenceResponse{}
		out.Body.Recurrence = rec
		return out, nil
	}
}

func listRecurrencesHandler(cfg ServerConfig) func(context.Context, *api.ListRecurrencesRequest) (*api.ListRecurrencesResponse, error) {
	return func(ctx context.Context, in *api.ListRecurrencesRequest) (*api.ListRecurrencesResponse, error) {
		if _, err := activeProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		list, err := cfg.DB.ListRecurrencesByProject(ctx, in.ProjectID)
		if err != nil {
			return nil, internalAPIError(err)
		}
		if list == nil {
			list = []db.Recurrence{}
		}
		defaultTimezone := cfg.defaultTimezone()
		for i := range list {
			resolveRecurrenceTimezone(&list[i], defaultTimezone)
		}
		out := &api.ListRecurrencesResponse{}
		out.Body.Recurrences = list
		return out, nil
	}
}

func showRecurrenceHandler(cfg ServerConfig) func(context.Context, *api.ShowRecurrenceRequest) (*api.ShowRecurrenceResponse, error) {
	return func(ctx context.Context, in *api.ShowRecurrenceRequest) (*api.ShowRecurrenceResponse, error) {
		rec, err := activeRecurrenceByUID(ctx, cfg.DB, in.ProjectID, in.RecurrenceUID)
		if err != nil {
			return nil, err
		}
		resolveRecurrenceTimezone(&rec, cfg.defaultTimezone())
		out := &api.ShowRecurrenceResponse{}
		out.Body.Recurrence = rec
		return out, nil
	}
}

func patchRecurrenceHandler(cfg ServerConfig) func(context.Context, *api.PatchRecurrenceRequest) (*api.PatchRecurrenceResponse, error) {
	return func(ctx context.Context, in *api.PatchRecurrenceRequest) (*api.PatchRecurrenceResponse, error) {
		actor, err := attributedActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		rev, err := parseIfMatchRevision(in.IfMatch)
		if err != nil {
			return nil, err
		}
		rec, err := activeRecurrenceByUID(ctx, cfg.DB, in.ProjectID, in.RecurrenceUID)
		if err != nil {
			return nil, err
		}
		if in.Body.Timezone != nil && *in.Body.Timezone == "Local" {
			// A future revision could become current before storage runs. Check
			// the read revision before granting the stored-Local exemption.
			if rev != rec.Revision {
				return nil, api.NewError(412, "revision_conflict",
					fmt.Sprintf("recurrence revision is %d", rec.Revision), "", nil)
			}
			if rec.Timezone != "Local" {
				return nil, api.NewError(400, "validation",
					"timezone: Local depends on the daemon host; use an IANA time zone such as America/New_York or UTC", "", nil)
			}
		}
		update := db.RecurrenceUpdate{
			Rule:     in.Body.RRule,
			DTStart:  in.Body.DTStart,
			Timezone: in.Body.Timezone,
		}
		if in.Body.Timezone != nil {
			update.ClearFallbackTimezone = true
		}
		if in.Body.Timezone == nil && in.Body.FallbackTimezone != nil {
			// Moving to the default: the daemon's, then the caller's own zone.
			timezone := cmp.Or(cfg.defaultTimezone(), *in.Body.FallbackTimezone, "UTC")
			if timezone == "Local" {
				return nil, api.NewError(400, "validation",
					"fallback_timezone: Local depends on the daemon host; use an IANA time zone such as America/New_York or UTC", "", nil)
			}
			update.Timezone = &timezone
			fallback := cmp.Or(*in.Body.FallbackTimezone, "UTC")
			if fallback == "Local" {
				return nil, api.NewError(400, "validation", "fallback_timezone: use an IANA time zone", "", nil)
			}
			if _, err := db.ValidateRecurrenceCore(rec.RRule, rec.DTStart, fallback); err != nil {
				return nil, api.NewError(400, "validation", err.Error(), "", nil)
			}
			update.FallbackTimezone = &fallback
		}
		if in.Body.Timezone == nil && in.Body.FallbackTimezone == nil && rec.FallbackTimezone != nil && (update.Rule != nil || update.DTStart != nil) {
			timezone := cmp.Or(cfg.defaultTimezone(), *rec.FallbackTimezone, "UTC")
			update.Timezone = &timezone
		}
		if in.Body.Template != nil {
			if rev != rec.Revision {
				return nil, api.NewError(412, "revision_conflict", fmt.Sprintf("recurrence revision is %d", rec.Revision), "", nil)
			}
			var labels []string
			if in.Body.Template.Labels != nil {
				labels = *in.Body.Template.Labels
			} else if err := json.Unmarshal([]byte(rec.TemplateLabels), &labels); err != nil {
				return nil, internalAPIError(err)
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
		if errors.Is(err, db.ErrFederatedReadOnly) {
			return nil, federationReadOnlyError(err)
		}
		if err != nil {
			return nil, internalAPIError(err)
		}
		out := &api.PatchRecurrenceResponse{}
		out.ETag = fmt.Sprintf(`"rev-%d"`, res.NewRevision)
		resolveRecurrenceTimezone(&res.Recurrence, cfg.defaultTimezone())
		out.Body.Recurrence = res.Recurrence
		out.Body.Changed = res.Changed
		if res.Changed {
			cfg.Publish().Event(in.ProjectID, res.Event)
		}
		return out, nil
	}
}

func resolveRecurrenceTimezone(rec *db.Recurrence, defaultTimezone string) {
	if rec.FallbackTimezone != nil {
		rec.Timezone = cmp.Or(defaultTimezone, *rec.FallbackTimezone, "UTC")
	}
}

func deleteRecurrenceHandler(cfg ServerConfig) func(context.Context, *api.DeleteRecurrenceRequest) (*api.DeleteRecurrenceResponse, error) {
	return func(ctx context.Context, in *api.DeleteRecurrenceRequest) (*api.DeleteRecurrenceResponse, error) {
		actor, err := attributedActor(ctx, in.Actor)
		if err != nil {
			return nil, err
		}
		rev, err := parseIfMatchRevision(in.IfMatch)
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
			if apiErr := federationReadOnlyError(err); apiErr != nil {
				return nil, apiErr
			}
			return nil, internalAPIError(err)
		}
		cfg.Publish().Event(in.ProjectID, event)
		return &api.DeleteRecurrenceResponse{}, nil
	}
}
