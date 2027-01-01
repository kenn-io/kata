package db

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
)

// FederationRecurrenceMetadataPrefix starts the meta keys that hold saved repeat links.
const FederationRecurrenceMetadataPrefix = "federation_recurrence."

// FederationImportMappingMetadataPrefix starts the meta keys that hold saved
// import mappings across federation project resets.
const FederationImportMappingMetadataPrefix = "federation_import_mapping."

// FederationImportMappingPendingPrefix starts the exact-lookup sentinel meta
// keys indicating that saved import mappings await federation replay completion.
const FederationImportMappingPendingPrefix = "federation_import_mapping_pending."

// FederationImportMappingMovePrefix holds unmatched reset-saved import mappings
// briefly while sibling spoke projects on the same hub complete one sync pass
// so issues moved before a former project's purge reset keep their mappings.
const FederationImportMappingMovePrefix = "federation_import_mapping_move."

// FederationImportMappingMovePendingPrefix marks a sibling spoke project that
// has not yet completed a sync pass after another project on the same hub reset.
const FederationImportMappingMovePendingPrefix = "federation_import_mapping_move_pending."

// FederationImportMappingMoveAnyPrefix is an exact-lookup sentinel indicating a
// project has at least one pending sibling move-mapping handoff to inspect.
const FederationImportMappingMoveAnyPrefix = "federation_import_mapping_move_any."

// FederationImportMappingMoveStore is an optional storage capability used by
// federation sync to check whether a spoke has a pending sibling move-mapping
// handoff that needs one fresh poll before held-poll deferral resumes, and to
// bind a held poll's token to any already-pending reset recovery.
type FederationImportMappingMoveStore interface {
	HasPendingFederationImportMappingMove(ctx context.Context, projectUID string) (bool, error)
	ArmFederationImportMappingPendingPull(ctx context.Context, projectID int64, token string) error
}

type federationBaselineCompleteKey struct{}

// WithFederationBaselineComplete marks a pull cursor advance that reached the
// end of the hub's current feed, allowing unmatched reset-saved import mappings
// to be discarded atomically with the cursor update.
func WithFederationBaselineComplete(ctx context.Context) context.Context {
	return context.WithValue(ctx, federationBaselineCompleteKey{}, true)
}

// FederationBaselineComplete reports whether ctx marks the end of a pull pass.
func FederationBaselineComplete(ctx context.Context) bool {
	done, _ := ctx.Value(federationBaselineCompleteKey{}).(bool)
	return done
}

type federationPullTokenKey struct{}

// WithFederationPullToken binds a unique token to a pull attempt so an older
// overlapping empty pull response cannot finalize a newer reset or expire a
// move-mapping handoff armed by a later pull.
func WithFederationPullToken(ctx context.Context, token string) context.Context {
	if token == "" {
		return ctx
	}
	return context.WithValue(ctx, federationPullTokenKey{}, token)
}

// FederationPullToken returns the pull-attempt token attached to ctx, or "".
func FederationPullToken(ctx context.Context) string {
	token, _ := ctx.Value(federationPullTokenKey{}).(string)
	return token
}

// SanitizeFederationImportMappingMeta clears instance-private status
// observation fields from a saved federation import mapping meta entry during
// ordinary JSONL restore, matching import_mappings replay policy.
func SanitizeFederationImportMappingMeta(value string) (string, error) {
	var fields map[string]jsontext.Value
	if err := json.Unmarshal([]byte(value), &fields); err != nil {
		return "", err
	}
	delete(fields, "observed_status")
	delete(fields, "observed_status_at")
	delete(fields, "pending_event_uid")
	delete(fields, "remote_locator")
	raw, err := json.Marshal(fields)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}
