package api

import (
	"encoding/json/jsontext"
	"reflect"

	"github.com/danielgtaylor/huma/v2"
)

// ProjectFederationHistoryRequest selects a page of retained events for one issue.
type ProjectFederationHistoryRequest struct {
	ProjectID       int64       `path:"project_id"`
	IssueUID        string      `path:"issue_uid"`
	AfterHubEventID int64       `query:"after_hub_event_id" minimum:"0" doc:"Return retained events after this hub event ID."`
	Limit           OptionalInt `query:"limit"`
}

// FederationAuditHistoryResponse returns a page and the current fetch checkpoint.
type FederationAuditHistoryResponse struct {
	Body FederationAuditHistoryBody
}

// FederationAuditHistoryBody pairs hub envelopes with their transfer progress.
type FederationAuditHistoryBody struct {
	Transfer FederationAuditHistoryTransfer `json:"transfer"`
	Events   []FederationHistoryEvent       `json:"events"`
}

// FederationAuditHistoryTransfer describes how far the spoke has read before the horizon.
type FederationAuditHistoryTransfer struct {
	IssueUID                   string `json:"issue_uid"`
	HorizonEventID             int64  `json:"horizon_event_id"`
	AcknowledgedThroughEventID int64  `json:"acknowledged_through_event_id"`
	Complete                   bool   `json:"complete" doc:"The hub replay-visible feed for this issue has been scanned below the replay horizon; move lineage retired behind a baseline is excluded."`
}

// FederationAuditHistoryClearRequest confirms removal of one local audit copy.
type FederationAuditHistoryClearRequest struct {
	ProjectID int64  `path:"project_id"`
	IssueUID  string `path:"issue_uid"`
	Confirm   string `header:"X-Kata-Confirm"`
}

// FederationAuditHistoryClearResponse reports whether a transfer was removed.
type FederationAuditHistoryClearResponse struct {
	Body struct {
		Cleared bool `json:"cleared"`
	}
}

// FederationHistoryEvent preserves empty payload objects on federation history wires.
type FederationHistoryEvent struct {
	EventEnvelope `json:",inline"`
	Payload       jsontext.Value `json:"payload,omitzero"`
}

// FetchFederationHistoryRequest selects the next durable fetch page.
type FetchFederationHistoryRequest struct {
	ProjectID int64       `path:"project_id"`
	IssueUID  string      `path:"issue_uid"`
	Limit     OptionalInt `query:"limit"`
}

// Schema retains the shared event contract.
func (FederationHistoryEvent) Schema(r huma.Registry) *huma.Schema {
	return r.Schema(reflect.TypeFor[EventEnvelope](), true, "EventEnvelope")
}
