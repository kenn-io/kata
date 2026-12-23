// Package api types for Plan 4 events endpoints. EventEnvelope is the JSON
// shape carried in SSE data: lines and the events array of PollEventsResponse;
// it mirrors db.Event one-for-one but lives in api so the wire schema stays
// independent of internal storage shape.
package api //nolint:revive // package name "api" is fixed by Plan 1 §4 wire-types layout.

import (
	"encoding/json/jsontext"
	"net/url"
	"reflect"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kata/internal/db"
)

// OptionalInt is a Huma-compatible query param wrapper for optional integers.
// It tracks whether the param was explicitly set (as opposed to absent/zero).
// Implements huma.SchemaProvider (schema appears as integer), huma.ParamWrapper
// (Huma parses into Value), and huma.ParamReactor (records whether provided).
type OptionalInt struct {
	Value int
	IsSet bool
}

// Schema implements huma.SchemaProvider so the OpenAPI schema is "integer"
// rather than the default struct schema.
func (OptionalInt) Schema(r huma.Registry) *huma.Schema {
	return huma.SchemaFromType(r, reflect.TypeFor[int]())
}

// Receiver returns the reflect.Value of the int field for Huma to parse into.
func (o *OptionalInt) Receiver() reflect.Value {
	return reflect.ValueOf(o).Elem().Field(0)
}

// OnParamSet records whether the query param was present in the request.
func (o *OptionalInt) OnParamSet(isSet bool, _ any) {
	o.IsSet = isSet
}

// EventEnvelope is the wire shape for a single event row. IssueUID is the
// canonical reference; IssueShortID is the rendered display value the daemon
// joins from the live issues table at response time (so old events render
// correctly across cutovers and federation merges).
type EventEnvelope struct {
	AttributedTeammate  string  `json:"attributed_teammate,omitempty" doc:"Retained display contributor; independent of routing and receipt identity."`
	OriginSpokeName     string  `json:"origin_spoke_name,omitempty"`
	EventID             int64   `json:"event_id"`
	EventUID            string  `json:"event_uid"`
	OriginInstanceUID   string  `json:"origin_instance_uid"`
	Type                string  `json:"type"`
	ProjectID           int64   `json:"project_id"`
	ProjectUID          string  `json:"project_uid"`
	ProjectName         string  `json:"project_name"`
	IssueID             *int64  `json:"issue_id,omitempty"`
	IssueUID            *string `json:"issue_uid,omitempty"`
	IssueShortID        *string `json:"issue_short_id,omitempty"`
	RelatedIssueID      *int64  `json:"related_issue_id,omitempty"`
	RelatedIssueUID     *string `json:"related_issue_uid,omitempty"`
	RelatedIssueShortID *string `json:"related_issue_short_id,omitempty"`
	Actor               string  `json:"actor"`
	HLCPhysicalMS       int64   `json:"hlc_physical_ms"`
	HLCCounter          int64   `json:"hlc_counter"`
	ContentHash         string  `json:"content_hash"`
	// Payload is the event-type-specific JSON object. Always valid JSON
	// because the schema enforces json_valid(payload) at write time.
	Payload   jsontext.Value `json:"payload,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
}

// EventReset is the data: payload of a sync.reset_required SSE frame and the
// stripped-down content of a poll response when the cursor falls inside a
// purge gap.
type EventReset struct {
	EventID      int64 `json:"event_id"`       // == ResetAfterID; mirrors the SSE id: line.
	ResetAfterID int64 `json:"reset_after_id"` // minimum safe resume cursor.
}

// EventTypeQuery is shared by project and global polls and the SSE stream.
type EventTypeQuery struct {
	Values       url.Values // The stream also checks cursor and project parameter presence.
	Types        []string   `query:"type,explode" doc:"Include event types starting with any of these literal, case-sensitive prefixes. Repeat for multiple prefixes."`
	ExcludeTypes []string   `query:"exclude_type,explode" doc:"Exclude event types starting with any of these literal, case-sensitive prefixes. Exclusions win. Reset signals always pass."`
}

// Resolve reads all repeated values, including blanks skipped by Huma.
func (in *EventTypeQuery) Resolve(ctx huma.Context) []error {
	q, err := cronQueryValues(ctx)
	if err != nil {
		return []error{err}
	}
	in.Values = q
	in.Types, in.ExcludeTypes = q["type"], q["exclude_type"]
	if !in.TypeFilter().Valid() {
		return []error{NewError(400, "validation", "type and exclude_type require nonempty text prefixes", "", nil)}
	}
	return nil
}

// TypeFilter returns the selection for a durable event read.
func (in EventTypeQuery) TypeFilter() db.EventTypeFilter {
	return db.EventTypeFilter{Prefixes: in.Types, ExcludePrefixes: in.ExcludeTypes}
}

// PollEventsRequest is GET /api/v1/projects/{project_id}/events (per-project).
// AfterID is exclusive; the response's NextAfterID is the cursor the client
// should pass on the next request. Limit defaults to 100 and is clamped to
// 1000 server-side; explicit zero or negative Limit returns 400 validation.
type PollEventsRequest struct {
	EventTypeQuery
	ProjectID                     int64       `path:"project_id"`
	Issue                         string      `query:"issue,omitempty" doc:"Filter subject history by issue short ID, qualified ref, or UID."`
	AfterID                       int64       `query:"after_id,omitempty"`
	Limit                         OptionalInt `query:"limit,omitempty"`
	IncludeEffectiveCloseEventUID bool        `query:"include_effective_close_event_uid,omitempty" doc:"Include the effective native close event UID in issue history when available."`
	Actor                         string      `query:"actor,omitempty" doc:"Actor the caller acts as. A soft-deleted issue's history is readable when restore would accept this actor; an authenticated principal's own actor takes precedence. Used only with issue= on a soft-deleted issue; ignored otherwise."`
}

// PollEventsGlobalRequest is GET /api/v1/events (cross-project). Same semantics
// as PollEventsRequest but without the path-level project_id, which Huma
// marks required and would reject requests to the global endpoint.
type PollEventsGlobalRequest struct {
	EventTypeQuery
	AfterID int64       `query:"after_id,omitempty"`
	Limit   OptionalInt `query:"limit,omitempty"`
}

// PollEventsBody is the response body for both polling endpoints.
type PollEventsBody struct {
	ResetRequired          bool            `json:"reset_required"`
	ResetAfterID           int64           `json:"reset_after_id,omitzero"`
	Events                 []EventEnvelope `json:"events"`        // always non-nil; empty array on no rows
	NextAfterID            int64           `json:"next_after_id"` // Resume after the last scanned event, or ResetAfterID on reset.
	EffectiveCloseEventUID string          `json:"effective_close_event_uid,omitempty"`
}

// PollEventsResponse is the response for both polling endpoints. ResetRequired
// signals a cursor invalidated by a purge or scope reset, or one past the
// daemon's current head; when true, Events is empty and the client should
// refetch state and resume from ResetAfterID.
type PollEventsResponse struct {
	IssueUID              string `header:"X-Kata-Events-Issue-UID" doc:"Resolved subject UID when the issue filter is applied, including empty pages."`
	EventFeatures         string `header:"X-Kata-Event-Features"`
	RequiredEventFeatures string `header:"X-Kata-Required-Event-Features"`
	Body                  PollEventsBody
}
