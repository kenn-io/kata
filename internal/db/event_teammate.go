package db

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"

	"go.kenn.io/kata/internal/teammate"
	"go.kenn.io/kata/internal/teammate/selection"
	"go.kenn.io/kata/internal/transcript"
)

// WithoutEventTeammate suppresses display attribution for writes derived from
// imported or provider-owned history while preserving request cancellation.
func WithoutEventTeammate(ctx context.Context) context.Context {
	return WithEventTranscript(selection.WithRequest(ctx, ""), transcript.Stamp{})
}

// StampEventTeammate appends the display field before native event hashing.
// Existing payload spelling is retained; imported events never call this helper.
func StampEventTeammate(ctx context.Context, kind, payload string) (string, error) {
	handle, _ := selection.FromRequest(ctx)
	if ctx.Value(recurringWriteKey{}) == true ||
		!contributorEvent(kind) {
		return payload, nil
	}
	if handle == "" && DisplayContribution(kind, []byte(payload)) == "" {
		return payload, nil
	}
	if err := teammate.Validate(handle); err != nil {
		return payload, err
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal([]byte(payload), &fields); err != nil {
		return payload, err
	}
	if fields == nil {
		return payload, nil
	}
	if _, ok := fields["attributed_teammate"]; ok {
		return payload, nil
	}
	encoded, err := json.Marshal(handle)
	if err != nil {
		return payload, err
	}
	separator := ""
	if len(fields) > 0 {
		separator = ","
	}
	end := strings.LastIndexByte(payload, '}')
	return payload[:end] + separator + `"attributed_teammate":` + string(encoded) + payload[end:], nil
}

func contributorEvent(kind string) bool {
	switch kind {
	case "issue.created", "issue.updated", "issue.commented", "issue.comment_edited",
		"issue.assigned", "issue.unassigned", "issue.assignment_renewed",
		"issue.priority_set", "issue.priority_cleared", "issue.labeled", "issue.unlabeled",
		"issue.metadata_updated", "issue.linked", "issue.unlinked", "issue.links_changed",
		"issue.closed", "issue.reopened", "issue.soft_deleted", "issue.restored", "issue.moved",
		"issue.external_root_bound", "issue.external_root_unbound", "issue.external_root_paused",
		"issue.external_root_resumed", "issue.external_field_resolved", "issue.external_field_conflicted", "issue.external_comment_resolved",
		"claim.acquired", "claim.released", "claim.force_released", "claim.violated":
		return true
	default:
		return false
	}
}

type eventTranscriptKey struct{}

// WithEventTranscript sets daemon-local provenance for native event writes.
func WithEventTranscript(ctx context.Context, stamp transcript.Stamp) context.Context {
	return context.WithValue(ctx, eventTranscriptKey{}, stamp)
}

// StampEventTranscript appends provenance to eligible native events before hashing.
func StampEventTranscript(ctx context.Context, kind, project, payload string) (string, error) {
	s, _ := ctx.Value(eventTranscriptKey{}).(transcript.Stamp)
	if s.Validate() != nil || (s.Project != "" && s.Project != project) || ctx.Value(recurringWriteKey{}) == true {
		return payload, nil
	}
	switch kind {
	case "issue.updated", "issue.metadata_updated", "issue.labeled", "issue.unlabeled", "issue.priority_set", "issue.priority_cleared", "issue.linked", "issue.unlinked", "issue.links_changed", "issue.reopened", "issue.soft_deleted", "issue.restored", "issue.moved":
	default:
		return payload, nil
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal([]byte(payload), &fields); err != nil {
		return payload, err
	}
	if fields == nil {
		return payload, nil
	}
	if _, exists := fields["transcript"]; exists {
		return payload, nil
	}
	encoded, err := json.Marshal(s.Transcript)
	if err != nil {
		return payload, err
	}
	separator := ""
	if len(fields) > 0 {
		separator = ","
	}
	end := strings.LastIndexByte(payload, '}')
	return payload[:end] + separator + `"transcript":` + string(encoded) + payload[end:], nil
}
