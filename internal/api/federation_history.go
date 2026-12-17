package api

import (
	"reflect"

	"github.com/danielgtaylor/huma/v2"
)

// OptionalInt64 records whether an integer query parameter was supplied.
type OptionalInt64 struct {
	Value int64
	IsSet bool
}

// Schema describes the query parameter as an integer.
func (OptionalInt64) Schema(r huma.Registry) *huma.Schema {
	return huma.SchemaFromType(r, reflect.TypeFor[int64]())
}

// Receiver provides the value for Huma to parse.
func (o *OptionalInt64) Receiver() reflect.Value { return reflect.ValueOf(o).Elem().Field(0) }

// OnParamSet records whether the caller supplied the parameter.
func (o *OptionalInt64) OnParamSet(isSet bool, _ any) { o.IsSet = isSet }

// ProjectFederationHistoryRequest selects a page of retained events for one issue.
type ProjectFederationHistoryRequest struct {
	ProjectID       int64         `path:"project_id"`
	IssueUID        string        `path:"issue_uid"`
	AfterHubEventID OptionalInt64 `query:"after_hub_event_id" minimum:"0" doc:"Return retained events after this hub event ID. Does not change the fetch checkpoint."`
	Limit           OptionalInt   `query:"limit"`
}

// FederationAuditHistoryResponse returns a page and the current fetch checkpoint.
type FederationAuditHistoryResponse struct {
	Body FederationAuditHistoryBody
}

// FederationAuditHistoryBody pairs hub envelopes with their transfer progress.
type FederationAuditHistoryBody struct {
	Transfer FederationAuditHistoryTransfer `json:"transfer"`
	Events   []EventEnvelope                `json:"events"`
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
