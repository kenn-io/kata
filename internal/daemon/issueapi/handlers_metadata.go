package issueapi

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/claimapi"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/metadata"
)

// registerMetadataHandlers installs the metadata read and patch routes.
func registerMetadataHandlers(humaAPI huma.API, cfg httpd.Config) {
	huma.Register(humaAPI, huma.Operation{
		OperationID: "getIssueMetadata",
		Method:      http.MethodGet,
		Path:        "/api/v1/projects/{project_id}/issues/{ref}/metadata",
	}, getIssueMetadataHandler(cfg))

	huma.Register(humaAPI, huma.Operation{
		OperationID: "patchIssueMetadata",
		Method:      "POST",
		Path:        "/api/v1/projects/{project_id}/issues/{ref}/metadata",
	}, patchIssueMetadataHandler(cfg))

	huma.Register(humaAPI, huma.Operation{
		OperationID: "patchProjectMetadata",
		Method:      "POST",
		Path:        "/api/v1/projects/{project_id}/metadata",
	}, patchProjectMetadataHandler(cfg))
}

func getIssueMetadataHandler(cfg httpd.Config) func(context.Context, *api.GetIssueMetadataRequest) (*api.GetIssueMetadataResponse, error) {
	return func(ctx context.Context, in *api.GetIssueMetadataRequest) (*api.GetIssueMetadataResponse, error) {
		iss, err := httpd.ActiveIssueByRef(ctx, cfg.DB, in.ProjectID, in.Ref, db.IncludeDeletedNo)
		if err != nil {
			return nil, err
		}
		out := &api.GetIssueMetadataResponse{}
		out.Body.Issue = api.IssueMetadataOut{
			ShortID:  iss.ShortID,
			Metadata: api.JSONRawObject(iss.Metadata),
			Revision: iss.Revision,
		}
		return out, nil
	}
}

func patchIssueMetadataHandler(cfg httpd.Config) func(context.Context, *api.PatchIssueMetadataRequest) (*api.PatchIssueMetadataResponse, error) {
	return func(ctx context.Context, in *api.PatchIssueMetadataRequest) (*api.PatchIssueMetadataResponse, error) {
		actor, err := httpd.AttributedActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		if metadata.HasNonNullAttachmentKey(in.Body.Patch) {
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
		rev, err := httpd.ParseOptionalIfMatchRevision(in.IfMatch)
		if err != nil {
			return nil, err
		}
		iss, err := httpd.ActiveIssueByRef(ctx, cfg.DB, in.ProjectID, in.Ref, db.IncludeDeletedNo)
		if err != nil {
			return nil, err
		}
		if err := claimapi.RequireFederatedIssueClaim(ctx, cfg, in.ProjectID, iss, actor); err != nil {
			return nil, err
		}
		guard, err := parseMetadataPatchGuard(in.Body.Patch, in.Body.Guard)
		if err != nil {
			return nil, err
		}
		res, err := cfg.DB.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
			IssueID:    iss.ID,
			IfMatchRev: rev,
			Actor:      actor,
			Patch:      in.Body.Patch,
			Guard:      guard,
		})
		if conflict, ok := errors.AsType[*db.RevisionConflictError](err); ok {
			return nil, api.NewError(412, "revision_conflict",
				fmt.Sprintf("issue revision is %d", conflict.CurrentRevision), "", nil)
		}
		if errors.Is(err, metadata.ErrInvalidValue) {
			return nil, api.NewError(400, "invalid_metadata_value", err.Error(), "", nil)
		}
		if conflict, ok := errors.AsType[*db.MetadataGuardConflictError](err); ok {
			return nil, api.NewError(409, "metadata_guard_failed", conflict.Error(), "", nil)
		}
		if errors.Is(err, db.ErrFederatedReadOnly) {
			return nil, httpd.FederationReadOnlyError(err)
		}
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}

		out := &api.PatchIssueMetadataResponse{}
		out.ETag = fmt.Sprintf(`"rev-%d"`, res.NewRevision)
		out.Body.Issue = res.Issue
		out.Body.Changed = res.Changed
		if res.Changed {
			ev := res.Event
			projected, err := httpd.ScopedMutationEvent(ctx, cfg.DB, &ev)
			if err != nil {
				return nil, err
			}
			out.Body.Event = projected
			// Wake SSE followers (kata events --tail) and hook consumers on
			// the persisted issue.metadata_updated event. Only broadcast when
			// the patch actually changed something — a no-op patch persists no
			// event and must not spuriously wake subscribers.
			cfg.Publish().Event(ev.ProjectID, ev)
		}
		return out, nil
	}
}

func parseMetadataPatchGuard(
	patch map[string]jsontext.Value,
	guard *api.MetadataPatchGuard,
) (*db.MetadataPatchGuard, error) {
	if guard == nil {
		return nil, nil
	}
	if strings.TrimSpace(guard.Key) == "" {
		return nil, api.NewError(400, "invalid_metadata_guard", "metadata guard key must not be empty", "", nil)
	}
	if _, ok := patch[guard.Key]; !ok {
		return nil, api.NewError(400, "invalid_metadata_guard", "metadata guard key must be present in patch", "", nil)
	}
	hasValue := guard.IfValue != nil
	hasAbsent := guard.IfAbsent != nil
	if hasValue == hasAbsent {
		return nil, api.NewError(400, "invalid_metadata_guard", "metadata guard requires exactly one of if_value or if_absent", "", nil)
	}
	if hasAbsent && !*guard.IfAbsent {
		return nil, api.NewError(400, "invalid_metadata_guard", "metadata guard if_absent must be true", "", nil)
	}
	var ifValue jsontext.Value
	if hasValue {
		ifValue = jsontext.Value(*guard.IfValue)
		if !jsontext.Value(ifValue).IsValid() {
			return nil, api.NewError(400, "invalid_metadata_guard", "metadata guard if_value must be valid JSON text", "", nil)
		}
	}
	if strings.TrimSpace(string(ifValue)) == "null" {
		return nil, api.NewError(400, "invalid_metadata_guard", "metadata guard if_value must not be null", "", nil)
	}
	return &db.MetadataPatchGuard{
		Key: guard.Key, IfValue: ifValue, IfAbsent: hasAbsent,
	}, nil
}

func patchProjectMetadataHandler(cfg httpd.Config) func(context.Context, *api.PatchProjectMetadataRequest) (*api.PatchProjectMetadataResponse, error) {
	return func(ctx context.Context, in *api.PatchProjectMetadataRequest) (*api.PatchProjectMetadataResponse, error) {
		actor, err := httpd.AttributedActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		rev, err := httpd.ParseOptionalIfMatchRevision(in.IfMatch)
		if err != nil {
			return nil, err
		}
		designateInbox := inboxDesignationPatch(in.Body.Patch)
		_, roleChange := in.Body.Patch[db.ProjectInboxRoleMetadataKey]
		_, producerChange := in.Body.Patch[db.ProjectEmbeddingMetadataKey]
		if producerChange && !httpd.ProjectDiagnosticOwnerAuthority(ctx) {
			return nil, api.NewError(http.StatusForbidden, "forbidden", "producer configuration requires daemon owner authority", "", nil)
		}
		if designateInbox && len(in.Body.Patch) != 1 {
			return nil, api.NewError(400, "invalid_inbox_designation",
				"Inbox designation cannot be combined with other metadata changes", "", nil)
		}
		ctx, err = httpd.AuthorizeHostProjectScope(ctx, []int64{in.ProjectID}, nil, designateInbox || producerChange)
		if err != nil {
			return nil, err
		}
		project, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID)
		if err != nil {
			return nil, err
		}
		if roleChange && len(in.Body.Patch) != 1 && db.ProjectHasInboxRole(project.Metadata) {
			return nil, api.NewError(400, "invalid_inbox_designation",
				"Inbox designation cannot be combined with other metadata changes", "", nil)
		}
		if designateInbox {
			res, err := cfg.DB.DesignateInboxProject(ctx, db.DesignateInboxProjectIn{
				ProjectID: in.ProjectID, IfMatchRev: rev, Actor: actor,
			})
			if conflict, ok := errors.AsType[*db.RevisionConflictError](err); ok {
				return nil, api.NewError(412, "revision_conflict",
					fmt.Sprintf("project revision is %d", conflict.CurrentRevision), "", nil)
			}
			if errors.Is(err, db.ErrNotFound) {
				return nil, httpd.ProjectAccessDenied()
			}
			if errors.Is(err, db.ErrFederatedReadOnly) {
				return nil, httpd.FederationReadOnlyError(err)
			}
			if err != nil {
				return nil, httpd.InternalAPIError(err)
			}
			out := &api.PatchProjectMetadataResponse{}
			out.ETag = fmt.Sprintf(`"rev-%d"`, res.NewRevision)
			out.Body.Project = res.Project
			out.Body.Changed = res.Changed
			for i := range res.Events {
				event := res.Events[i]
				if event.ProjectID == in.ProjectID {
					out.Body.Event = &event
				}
				cfg.Publish().Event(event.ProjectID, event)
			}
			return out, nil
		}
		res, err := cfg.DB.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
			ProjectID:           in.ProjectID,
			IfMatchRev:          rev,
			Actor:               actor,
			Patch:               in.Body.Patch,
			RejectCombinedInbox: true,
		})
		if conflict, ok := errors.AsType[*db.RevisionConflictError](err); ok {
			return nil, api.NewError(412, "revision_conflict",
				fmt.Sprintf("project revision is %d", conflict.CurrentRevision), "", nil)
		}
		if errors.Is(err, db.ErrInvalidInboxDesignation) {
			return nil, api.NewError(400, "invalid_inbox_designation",
				"Inbox designation cannot be combined with other metadata changes", "", nil)
		}
		if errors.Is(err, db.ErrNotFound) {
			return nil, httpd.ProjectAccessDenied()
		}
		if errors.Is(err, metadata.ErrInvalidValue) {
			return nil, api.NewError(400, "invalid_metadata_value", err.Error(), "", nil)
		}
		if errors.Is(err, db.ErrFederatedReadOnly) {
			return nil, httpd.FederationReadOnlyError(err)
		}
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		out := &api.PatchProjectMetadataResponse{}
		out.ETag = fmt.Sprintf(`"rev-%d"`, res.NewRevision)
		out.Body.Project = res.Project
		out.Body.Changed = res.Changed
		if res.Changed {
			if res.InboxEvent != nil {
				cfg.Publish().Event(res.InboxEvent.ProjectID, *res.InboxEvent)
			}
			if res.Event.ID != 0 {
				ev := res.Event
				out.Body.Event = &ev
				// Wake SSE followers and hook consumers on the persisted
				// project metadata or local Inbox event. No broadcast on a no-op patch.
				cfg.Publish().Event(ev.ProjectID, ev)
			} else if res.InboxEvent != nil {
				ev := *res.InboxEvent
				out.Body.Event = &ev
			}
		}
		return out, nil
	}
}

func inboxDesignationPatch(patch map[string]jsontext.Value) bool {
	role, ok := patch["role"]
	if !ok {
		return false
	}
	var value string
	return json.Unmarshal(role, &value) == nil && value == "inbox"
}
