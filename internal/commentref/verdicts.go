package commentref

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
)

// Evaluate derives live verification verdicts for issueUID from an authorized
// comment graph. Rebuttals resolve the original dispute rather than becoming
// independent close blockers.
func Evaluate(comments []Record, issueUID string) db.Verification {
	v := db.Verification{
		Claims:          map[string]db.ClaimVerdict{},
		Confirmed:       []db.ConfirmedClaim{},
		OpenRefutations: []db.OpenRefutation{},
	}
	byUID := make(map[string]Record, len(comments))
	incoming := make(map[string][]Record)
	for _, r := range comments {
		byUID[r.UID] = r
	}
	for _, r := range comments {
		if _, exists := byUID[r.ReplyToUID]; !exists {
			continue
		}
		incoming[r.ReplyToUID] = append(incoming[r.ReplyToUID], r)
	}
	superseded := func(uid string) bool {
		for _, r := range incoming[uid] {
			if r.ReplyKind == "supersede" {
				return true
			}
		}
		return false
	}
	// Unknown results (cycles or depth exhaustion) keep the original dispute open.
	type disputeState struct{ open, known bool }
	var dispute func(Record, int, map[string]bool) disputeState
	dispute = func(r Record, depth int, path map[string]bool) disputeState {
		if superseded(r.UID) || superseded(r.ReplyToUID) {
			return disputeState{false, true}
		}
		if depth >= 8 || path[r.UID] {
			return disputeState{true, false}
		}
		path[r.UID] = true
		defer delete(path, r.UID)
		unknown := false
		for _, reply := range incoming[r.UID] {
			if reply.ReplyKind == "refute" && db.VerdictBodyQualifies(reply.Body) {
				child := dispute(reply, depth+1, path)
				if child.known && child.open {
					return disputeState{false, true}
				}
				unknown = unknown || !child.known
			}
		}
		return disputeState{true, !unknown}
	}
	for _, target := range byUID {
		if target.IssueUID != issueUID {
			continue
		}
		kind := target.ReplyKind
		if target.OriginalReplyKind != "" {
			kind = target.OriginalReplyKind
		}
		claimVerdict := db.ClaimVerdict{
			Eligible: kind != "confirm" && kind != "refute" && !superseded(target.UID),
		}
		confirmations := 0
		hasOpenRefutation := false
		for _, r := range incoming[target.UID] {
			if r.ReplyKind == "confirm" || r.ReplyKind == "refute" {
				v.Activity = true
			}
			if r.ReplyKind == "confirm" && !superseded(r.UID) &&
				independentPrincipal(r, target) && db.VerdictBodyQualifies(r.Body) {
				if !confirmationFollowsEdit(r.CreatedAt, target.EditedAt) {
					claimVerdict.HasStaleConfirmation = true
					continue
				}
				confirmations++
				claimVerdict.Confirmations = append(claimVerdict.Confirmations, verdictHandle(r, issueUID))
			}
			if r.ReplyKind != "refute" {
				continue
			}
			result := dispute(r, 0, map[string]bool{})
			if result.open || !result.known {
				hasOpenRefutation = true
				claimVerdict.OpenRefutations = append(claimVerdict.OpenRefutations, verdictHandle(r, issueUID))
				// Redacting an objection does not withdraw it, but its current
				// body must still qualify to support a refuted close.
				if independentPrincipal(r, target) && db.VerdictBodyQualifies(r.Body) {
					claimVerdict.IndependentRefutations = append(claimVerdict.IndependentRefutations, verdictHandle(r, issueUID))
				}
				if kind == "refute" {
					continue
				}
				summary := []rune(strings.Join(strings.Fields(r.Body), " "))
				if len(summary) > 80 {
					summary = summary[:80]
				}
				v.OpenRefutations = append(v.OpenRefutations, db.OpenRefutation{
					Refutation: verdictHandle(r, issueUID),
					Target:     verdictHandle(target, issueUID),
					Author:     r.Author,
					Teammate:   r.Teammate,
					Summary:    string(summary),
				})
			}
		}
		slices.Sort(claimVerdict.Confirmations)
		slices.Sort(claimVerdict.OpenRefutations)
		slices.Sort(claimVerdict.IndependentRefutations)
		handle := verdictHandle(target, issueUID)
		v.Claims[handle] = claimVerdict
		if claimVerdict.Eligible && confirmations > 0 && !hasOpenRefutation {
			v.Confirmed = append(v.Confirmed, db.ConfirmedClaim{
				Comment:       handle,
				Confirmations: confirmations,
			})
		}
	}
	slices.SortFunc(v.Confirmed, func(a, b db.ConfirmedClaim) int { return cmp.Compare(a.Comment, b.Comment) })
	slices.SortFunc(v.OpenRefutations, func(a, b db.OpenRefutation) int { return cmp.Compare(a.Refutation, b.Refutation) })
	return v
}

// independentPrincipal reports whether reply comes from a different account or
// a different named teammate under the same account (for example, two agent
// teammates collaborating under one operator identity). When both comments
// carry verified root attribution receipts, verified account identities
// (AuthorityUID + AccountableActor) and receipt teammate identities are
// compared instead of raw source author labels. Local/legacy comments fall
// back to raw Author and Teammate labels.
func independentPrincipal(reply, target Record) bool {
	replyVerified := reply.Verification == "verified" && reply.AccountableActor != ""
	targetVerified := target.Verification == "verified" && target.AccountableActor != ""
	replyTeammate := principalTeammate(reply, replyVerified)
	targetTeammate := principalTeammate(target, targetVerified)
	if replyTeammate != targetTeammate {
		return true
	}
	switch {
	case replyVerified && targetVerified:
		return reply.AuthorityUID != target.AuthorityUID || reply.AccountableActor != target.AccountableActor
	case replyVerified:
		return target.Author != reply.Author && target.Author != reply.AccountableActor
	case targetVerified:
		return reply.Author != target.Author && reply.Author != target.AccountableActor
	default:
		return reply.Author != target.Author
	}
}

func principalTeammate(r Record, verified bool) string {
	if verified {
		return r.AttributionView.Teammate
	}
	if r.Teammate != "" {
		return r.Teammate
	}
	return r.AttributionView.Teammate
}

func confirmationFollowsEdit(created time.Time, edited *time.Time) bool {
	if edited == nil {
		return true
	}
	// Millisecond edit stamps cannot establish ordering within that bucket,
	// even when a confirmation retains finer precision. Reject that ambiguity.
	if edited.Nanosecond()%int(time.Millisecond) == 0 {
		created = created.Truncate(time.Millisecond)
	}
	return created.After(*edited)
}

func verdictHandle(r Record, issueUID string) string {
	handle := r.Handle
	if handle == "" {
		handle = "c:" + strings.ToLower(r.UID)
	}
	return HandleForIssue(handle, r.IssueUID, r.IssueShortID, issueUID)
}
