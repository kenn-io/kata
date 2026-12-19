package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
)

var (
	// ErrConfirmationRequired indicates verify.required=true blocked a done close without confirmed evidence.
	ErrConfirmationRequired = errors.New("verify.required=true requires confirmed evidence")
	// ErrVerificationStale indicates comments or issue lifecycle events changed after close verification ran.
	ErrVerificationStale = errors.New("verification state changed before close")
)

// Verification is derived from live, authorized comment edges on read and is
// never persisted as issue state. Confirmed claims have no open refutation.
type Verification struct {
	Evidence        []VerdictEvidence       `json:"evidence,omitempty"`
	Claims          map[string]ClaimVerdict `json:"-"`
	Required        bool                    `json:"required"`
	Confirmed       []ConfirmedClaim        `json:"confirmed"`
	OpenRefutations []OpenRefutation        `json:"open_refutations"`
	Activity        bool                    `json:"-"`
}

// ConfirmedClaim counts independent confirmations on one live claim comment.
type ConfirmedClaim struct {
	Comment       string `json:"comment"`
	Confirmations int    `json:"confirmations"`
}

// OpenRefutation identifies one unresolved dispute on an issue comment.
type OpenRefutation struct {
	Refutation string `json:"refutation"`
	Target     string `json:"target"`
	Author     string `json:"author"`
	Teammate   string `json:"teammate,omitempty"`
	Summary    string `json:"summary,omitempty"`
}

// ClaimVerdict retains per-claim details for validating explicit close citations.
type ClaimVerdict struct {
	Eligible               bool
	Confirmations          []string
	OpenRefutations        []string
	IndependentRefutations []string
}

// VerdictEvidence records a cited claim on a closed issue's summary.
type VerdictEvidence struct {
	Type    string `json:"type"`
	Comment string `json:"comment"`
}

// VerificationRequired reports whether issue metadata sets verify.required=true.
func VerificationRequired(issue Issue) bool {
	var values map[string]jsontext.Value
	if json.Unmarshal([]byte(issue.Metadata), &values) != nil {
		return false
	}
	var required bool
	return json.Unmarshal(values["verify.required"], &required) == nil && required
}

// CloseVerificationFence returns the current event and purge high-water mark
// for a project before reading its comment graph. Including completed purge
// cursors ensures earlier purges (which advance the event sequence without
// inserting an events row) do not trip CheckCloseVerificationTx on later valid
// closes, while purges committed afterward still invalidate verification.
func CloseVerificationFence(ctx context.Context, store Storage, projectID int64) (int64, error) {
	maxID, err := store.MaxEventID(ctx)
	if err != nil {
		return 0, err
	}
	purgeResetID, err := store.PurgeResetCheck(ctx, maxID, projectID)
	if err != nil {
		return 0, err
	}
	return max(maxID, purgeResetID), nil
}

// HasBlockerFindings queries only the existence of blocker roots on an issue.
func HasBlockerFindings(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, issueID int64, placeholder string) (bool, error) {
	var exists bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM comments WHERE issue_id = `+placeholder+` AND finding_severity = 'blocker')`, issueID).Scan(&exists)
	return exists, err
}

// CheckCloseVerificationTx enforces verify.required=true and the project
// comment/lifecycle/link/purge event fence atomically inside the close
// transaction. movedFromExpr extracts payload.from_project_uid using the
// backend's indexed JSON expression (matching idx_events_moved_from_id).
func CheckCloseVerificationTx(
	ctx context.Context,
	q interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	},
	issue Issue,
	reason string,
	evidence []Evidence,
	fenceEventID *int64,
	blockerOnly bool,
	movedFromExpr string,
	bind func(int) string,
) error {
	if reason == "done" && VerificationRequired(issue) {
		hasConfirmed := false
		for _, e := range evidence {
			if e.Type == "confirmed" {
				hasConfirmed = true
				break
			}
		}
		if !hasConfirmed {
			return ErrConfirmationRequired
		}
	}
	if fenceEventID == nil {
		return nil
	}
	if blockerOnly {
		exists, err := HasBlockerFindings(ctx, q, issue.ID, bind(1))
		if err != nil {
			return err
		}
		if !exists {
			return nil
		}
	}
	var changed bool
	// #nosec G202 -- Only backend placeholders and static indexed JSON expressions are concatenated into static SQL.
	query := `SELECT EXISTS(
		SELECT 1 FROM events
		WHERE project_id = ` + bind(1) + ` AND id > ` + bind(2) + `
		  AND type IN (
		    'issue.created', 'issue.commented', 'issue.comment_edited',
		    'issue.soft_deleted', 'issue.restored',
		    'issue.moved', 'issue.snapshot', '` + RepeatedImportEventType + `',
		    'issue.linked', 'issue.unlinked', 'issue.links_changed',
		    'project.author_rewritten', 'project.merged'
		  )
	) OR EXISTS(
		SELECT 1 FROM events
		WHERE type = 'issue.moved'
		  AND ` + movedFromExpr + ` = ` + bind(3) + `
		  AND id > ` + bind(4) + `
	) OR EXISTS(
		SELECT 1 FROM purge_log
		WHERE project_id = ` + bind(5) + `
		  AND purge_reset_after_event_id IS NOT NULL
		  AND purge_reset_after_event_id > ` + bind(6) + `
	)`
	if err := q.QueryRowContext(
		ctx,
		query,
		issue.ProjectID, *fenceEventID,
		issue.ProjectUID, *fenceEventID,
		issue.ProjectID, *fenceEventID,
	).Scan(&changed); err != nil {
		return err
	}
	if changed {
		return ErrVerificationStale
	}
	// Propagated stream resets cover issues moved out of this project and then
	// purged in their destination, which deletes the issue.moved event and
	// records purge_log under the destination project.
	resetCursor, err := ProjectStreamResetAfter(ctx, q, *fenceEventID, issue.ProjectID)
	if err != nil {
		return err
	}
	if resetCursor > 0 {
		return ErrVerificationStale
	}
	// Attribution UI resets cover delayed federated historical-envelope events
	// (such as issue.comment_edited stored in a moved issue's former project)
	// that materialize onto this project via RecordFederationCurrentProjectResets.
	attributionReset, err := AttributionUIResetAfter(ctx, q, *fenceEventID, issue.ProjectID)
	if err != nil {
		return err
	}
	if attributionReset > 0 {
		return ErrVerificationStale
	}
	return nil
}
