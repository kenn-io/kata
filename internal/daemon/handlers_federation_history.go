package daemon

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/pkg/client/generated"
)

func registerFederationHistoryHandlers(humaAPI huma.API, cfg ServerConfig) {
	const path = "/api/v1/projects/{project_id}/issues/{issue_uid}/federation/history"
	huma.Register(humaAPI, huma.Operation{OperationID: "fetchIssueFederationHistory", Method: http.MethodPost, Path: path}, func(ctx context.Context, in *api.FetchFederationHistoryRequest) (*api.FederationAuditHistoryResponse, error) {
		return issueFederationHistory(ctx, cfg, &api.ProjectFederationHistoryRequest{ProjectID: in.ProjectID, IssueUID: in.IssueUID, Limit: in.Limit}, true)
	})
	huma.Register(humaAPI, huma.Operation{OperationID: "getIssueFederationHistory", Method: http.MethodGet, Path: path}, func(ctx context.Context, in *api.ProjectFederationHistoryRequest) (*api.FederationAuditHistoryResponse, error) {
		return issueFederationHistory(ctx, cfg, in, false)
	})
	huma.Register(humaAPI, huma.Operation{OperationID: "clearIssueFederationHistory", Method: http.MethodDelete, Path: path}, func(ctx context.Context, in *api.FederationAuditHistoryClearRequest) (*api.FederationAuditHistoryClearResponse, error) {
		if err := validateExactConfirm(in.Confirm, "CLEAR FEDERATION AUDIT HISTORY"); err != nil {
			return nil, err
		}
		if _, err := activeProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		n, err := cfg.DB.ClearFederationHistory(ctx, in.ProjectID, in.IssueUID)
		if err != nil {
			return nil, internalAPIError(err)
		}
		out := &api.FederationAuditHistoryClearResponse{}
		out.Body.Cleared = n > 0
		return out, nil
	})
}

func issueFederationHistory(ctx context.Context, cfg ServerConfig, in *api.ProjectFederationHistoryRequest, fetch bool) (*api.FederationAuditHistoryResponse, error) {
	limit, err := resolveLimit(in.Limit)
	if err != nil {
		return nil, err
	}
	project, err := activeProjectByID(ctx, cfg.DB, in.ProjectID)
	if err != nil {
		return nil, err
	}
	issue, err := cfg.DB.IssueByUID(ctx, in.IssueUID, db.IncludeDeletedYes)
	if errors.Is(err, db.ErrNotFound) || err == nil && issue.ProjectID != project.ID {
		return nil, api.NewError(404, "not_found", "issue not found", "", nil)
	}
	if err != nil {
		return nil, internalAPIError(err)
	}
	after := in.AfterHubEventID
	if fetch {
		var checkpoint int64
		if err := fetchIssueHistoryPage(ctx, cfg, project, issue.UID, limit, &checkpoint); err != nil {
			return nil, err
		}
		after = checkpoint
	}
	page, err := cfg.DB.FederationHistory(ctx, project.ID, issue.UID, after, limit)
	if errors.Is(err, db.ErrNotFound) {
		return nil, api.NewError(404, "federation_history_not_found", "no retained history transfer for this issue", "", nil)
	}
	if err != nil {
		return nil, internalAPIError(err)
	}
	t := page.Transfer
	binding, err := cfg.DB.FederationBindingByProject(ctx, project.ID)
	if errors.Is(err, db.ErrNotFound) || err == nil && t.HorizonEventID != binding.ReplayHorizonEventID {
		return nil, api.NewError(409, "federation_history_changed", "replay horizon changed", "clear this issue's retained history before retrying", nil)
	}
	if err != nil {
		return nil, internalAPIError(err)
	}
	out := &api.FederationAuditHistoryResponse{}
	out.Body.Transfer = api.FederationAuditHistoryTransfer{IssueUID: t.IssueUID, HorizonEventID: t.HorizonEventID, AcknowledgedThroughEventID: t.AcknowledgedThroughEventID, Complete: t.Complete}
	out.Body.Events = make([]api.EventEnvelope, len(page.Events))
	for i, e := range page.Events {
		if err := json.Unmarshal(e.Envelope, &out.Body.Events[i], json.RejectUnknownMembers(true)); err != nil {
			return nil, api.NewError(409, "federation_history_envelope_unsupported", "stored history envelope cannot be decoded", "upgrade Kata or clear and fetch this issue history again", nil)
		}
	}
	return out, nil
}

func fetchIssueHistoryPage(ctx context.Context, cfg ServerConfig, project db.Project, uid string, limit int, checkpoint *int64) error {
	binding, err := cfg.DB.FederationBindingByProject(ctx, project.ID)
	if errors.Is(err, db.ErrNotFound) || err == nil && (!binding.IsDirectSpoke() || !binding.Enabled) {
		return api.NewError(409, "federation_history_unsupported", "issue history requires an enabled direct spoke binding", "", nil)
	}
	if err != nil {
		return internalAPIError(err)
	}
	page, err := cfg.DB.FederationHistory(ctx, project.ID, uid, 0, 1)
	if errors.Is(err, db.ErrNotFound) {
		t := db.FederationHistoryTransfer{ProjectID: project.ID, IssueUID: uid, HorizonEventID: binding.ReplayHorizonEventID}
		if err := cfg.DB.PutFederationHistoryPage(ctx, db.FederationHistoryPage{Transfer: t}); err != nil {
			return internalAPIError(err)
		}
		page, err = cfg.DB.FederationHistory(ctx, project.ID, uid, 0, 1)
	}
	if errors.Is(err, db.ErrNotFound) {
		return api.NewError(409, "federation_history_changed", "binding changed while starting history", "retry after checking federation status", nil)
	}
	if err != nil {
		return internalAPIError(err)
	}
	t := page.Transfer
	*checkpoint = t.AcknowledgedThroughEventID
	if t.HorizonEventID != binding.ReplayHorizonEventID {
		return api.NewError(409, "federation_history_changed", "replay horizon changed", "clear this issue's retained history before retrying", nil)
	}
	if t.Complete {
		return nil
	}
	poll, err := pollAuditHistory(ctx, cfg, project.UID, binding, t, limit)
	if err != nil {
		return err
	}
	page.Events = nil
	last := t.AcknowledgedThroughEventID
	for _, event := range poll.Events {
		if event.IssueUID == nil || *event.IssueUID != uid || event.EventID <= last || event.EventUID == "" || event.ContentHash == "" {
			return api.NewError(502, "invalid_hub_response", "hub returned an invalid issue history page", "", nil)
		}
		if event.EventID >= t.HorizonEventID {
			page.Transfer.Complete = true
			break
		}
		envelope, err := json.Marshal(event)
		if err != nil {
			return internalAPIError(err)
		}
		page.Events = append(page.Events, db.FederationHistoryEvent{EventUID: event.EventUID, HubEventID: event.EventID, ContentHash: event.ContentHash, Envelope: envelope})
		last = event.EventID
	}
	page.Transfer.Complete = page.Transfer.Complete || len(poll.Events) == 0 || last == t.HorizonEventID-1
	if err := cfg.DB.PutFederationHistoryPage(ctx, page); err != nil {
		if errors.Is(err, db.ErrFederationHistoryHashConflict) {
			return api.NewError(409, "federation_history_hash_conflict", "hub event conflicts with a live event", "inspect the event before retrying", nil)
		}
		if errors.Is(err, db.ErrRemoteEventConflict) {
			return api.NewError(409, "federation_history_conflict", "history changed while fetching a page", "inspect retained history before retrying", nil)
		}
		return internalAPIError(err)
	}
	return nil
}

const federationHistoryRequestTimeout = 15 * time.Second

func pollAuditHistory(ctx context.Context, cfg ServerConfig, projectUID string, binding db.FederationBinding, t db.FederationHistoryTransfer, limit int) (api.PollEventsBody, error) {
	var poll api.PollEventsBody
	var wire struct {
		Schema             string `json:"$schema"`
		api.PollEventsBody `json:",inline"`
	}
	ctx, cancel := context.WithTimeout(ctx, federationHistoryRequestTimeout)
	defer cancel()
	client, _, origin, err := resolveCronHubTransport(ctx, cfg, projectUID, binding)
	if err != nil {
		return poll, err
	}
	apiClient, err := generated.NewDefaultClient(origin, runtime.WithHTTPClient(boundedProbeDoer{client: client, limit: 64 << 20}))
	if err != nil {
		return poll, internalAPIError(err)
	}
	features := db.SupportedEventFeatures
	resp, err := apiClient.PollFederationProjectEventsWithResponse(ctx, &generated.PollFederationProjectEventsRequestOptions{
		PathParams: &generated.PollFederationProjectEventsPath{ProjectID: binding.HubProjectID},
		Header:     &generated.PollFederationProjectEventsHeaders{XKataEventFeatures: &features},
		Query:      &generated.PollFederationProjectEventsQuery{IssueUID: &t.IssueUID, AfterID: &t.AcknowledgedThroughEventID, Limit: new(int64(limit))},
	})
	if resp == nil {
		return poll, api.NewError(502, "federation_history_unavailable", "could not contact hub for retained issue history", "check hub connectivity and page size", nil)
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return poll, api.NewError(502, "federation_history_unauthorized", "hub rejected federation credentials", "check enrollment and credentials", nil)
	case http.StatusForbidden:
		return poll, api.NewError(502, "federation_history_forbidden", "hub denied access to issue history", "check enrollment and pull authorization", nil)
	case http.StatusNotFound:
		return poll, api.NewError(502, "federation_history_hub_not_found", "hub could not find the issue history", "check issue ownership and enrollment", nil)
	case http.StatusOK:
	default:
		return poll, api.NewError(502, "federation_history_unavailable", "hub did not return retained issue history", "check hub status and enrollment", nil)
	}
	if db.RequireEventFeatures(db.SupportedEventFeatures, resp.HTTPResponse.Header.Get(db.RequiredEventFeaturesHeader)) != nil {
		return poll, api.NewError(502, "federation_history_unsupported_features", "hub history requires unsupported event features", "upgrade Kata before retrying", nil)
	}
	if err != nil || json.Unmarshal(resp.Body, &wire, json.RejectUnknownMembers(true)) != nil || wire.Events == nil && !wire.ResetRequired {
		return poll, api.NewError(502, "invalid_hub_response", "hub returned an invalid issue history page", "check hub compatibility", nil)
	}
	poll = wire.PollEventsBody
	if poll.ResetRequired {
		return poll, api.NewError(409, "federation_history_reset", "hub no longer serves this range", "check federation status before retrying", nil)
	}
	return validateAuditHistoryPage(poll)
}

func validateAuditHistoryPage(poll api.PollEventsBody) (api.PollEventsBody, error) {
	for i := range poll.Events {
		event := &poll.Events[i]
		if len(event.Payload) == 0 {
			event.Payload = jsontext.Value(`{}`)
		}
		remote := db.RemoteEvent{EventUID: event.EventUID, OriginInstanceUID: event.OriginInstanceUID,
			ProjectUID: event.ProjectUID, ProjectName: event.ProjectName, IssueUID: event.IssueUID,
			RelatedIssueUID: event.RelatedIssueUID, Type: event.Type, Actor: event.Actor,
			HLCPhysicalMS: event.HLCPhysicalMS, HLCCounter: event.HLCCounter,
			ContentHash: event.ContentHash, Payload: event.Payload, CreatedAt: event.CreatedAt}
		if _, _, err := db.ValidateRemoteEventContentHash(remote); err != nil {
			return poll, api.NewError(502, "invalid_hub_response", fmt.Sprintf("hub returned invalid content hash for event %s", event.EventUID), "", nil)
		}
	}
	return poll, nil
}
