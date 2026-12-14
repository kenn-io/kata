package commentref

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
)

const confirmationBody = "I checked all samples against the calibration report."

func makeVerdictRecord(uid, issueUID, author, teammate, replyTo, replyKind, body string, created time.Time, edited *time.Time) Record {
	return Record{
		UID:          uid,
		Author:       author,
		Teammate:     teammate,
		Body:         body,
		ReplyToUID:   replyTo,
		ReplyKind:    replyKind,
		CreatedAt:    created,
		EditedAt:     edited,
		IssueUID:     issueUID,
		IssueShortID: "iss1",
		Handle:       "c:" + strings.ToLower(uid[len(uid)-6:]),
	}
}

func TestEvaluate_ConfirmationIndependenceAndEdits(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	editedSameMS := base.Add(10 * time.Millisecond)
	confirmSameMSWithNanos := editedSameMS.Add(500 * time.Microsecond)
	confirmAfter := editedSameMS.Add(2 * time.Millisecond)

	claim := makeVerdictRecord("01ARZ3NDEKTSV4RRFFQ69G5001", "ISSUE1", "alice", "dev", "", "", "claim body", base, &editedSameMS)
	selfConfirm := makeVerdictRecord("01ARZ3NDEKTSV4RRFFQ69G5002", "ISSUE1", "alice", "dev", claim.UID, "confirm", confirmationBody, confirmAfter, nil)
	sameMSConfirm := makeVerdictRecord("01ARZ3NDEKTSV4RRFFQ69G5003", "ISSUE1", "bob", "", claim.UID, "confirm", confirmationBody, confirmSameMSWithNanos, nil)
	otherTeammate := makeVerdictRecord("01ARZ3NDEKTSV4RRFFQ69G5004", "ISSUE1", "alice", "reviewer", claim.UID, "confirm", confirmationBody, confirmAfter, nil)

	v := Evaluate([]Record{claim, selfConfirm, sameMSConfirm, otherTeammate}, "ISSUE1")
	assert.True(t, v.Activity)
	require.Len(t, v.Confirmed, 1)
	assert.Equal(t, "c:9g5001", v.Confirmed[0].Comment)
	assert.Equal(t, 1, v.Confirmed[0].Confirmations)
	assert.Equal(t, []string{"c:9g5004"}, v.Claims["c:9g5001"].Confirmations)
	assert.False(t, v.Claims["c:9g5004"].Eligible, "verdict replies are not eligible claims")
}

func TestEvaluate_ConfirmationBodyAfterEdit(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	edited := base.Add(time.Minute)
	claim := makeVerdictRecord("01ARZ3NDEKTSV4RRFFQ69G5001", "ISSUE1", "alice", "", "", "", "claim", base, nil)
	confirm := makeVerdictRecord("01ARZ3NDEKTSV4RRFFQ69G5002", "ISSUE1", "bob", "", claim.UID, "confirm", strings.Repeat("é", 39), base.Add(time.Second), &edited)
	assert.Empty(t, Evaluate([]Record{claim, confirm}, claim.IssueUID).Confirmed)
	confirm.Body = strings.Repeat("é", 37) + " \n\t   é"
	assert.Empty(t, Evaluate([]Record{claim, confirm}, claim.IssueUID).Confirmed)
	confirm.Body += "é"
	assert.Len(t, Evaluate([]Record{claim, confirm}, claim.IssueUID).Confirmed, 1)
}

func TestEvaluate_RefutationsRebuttalsAndSuperseded(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	claim := makeVerdictRecord("01ARZ3NDEKTSV4RRFFQ69G6001", "ISSUE1", "alice", "", "", "", "claim", base, nil)
	confirm := makeVerdictRecord("01ARZ3NDEKTSV4RRFFQ69G6002", "ISSUE1", "bob", "", claim.UID, "confirm", confirmationBody, base.Add(time.Second), nil)
	refute := makeVerdictRecord("01ARZ3NDEKTSV4RRFFQ69G6003", "ISSUE1", "carol", "", claim.UID, "refute", "The measurements omit the first sample from each batch.", base.Add(2*time.Second), nil)

	contested := Evaluate([]Record{claim, confirm, refute}, "ISSUE1")
	assert.Empty(t, contested.Confirmed)
	require.Len(t, contested.OpenRefutations, 1)
	assert.Equal(t, "c:9g6003", contested.OpenRefutations[0].Refutation)
	assert.Equal(t, "c:9g6001", contested.OpenRefutations[0].Target)
	assert.Equal(t, "The measurements omit the first sample from each batch.", contested.OpenRefutations[0].Summary)

	// Rebutting the refutation resolves the dispute and restores confirmation.
	rebuttal := makeVerdictRecord("01ARZ3NDEKTSV4RRFFQ69G6004", "ISSUE1", "dave", "", refute.UID, "refute", "The helper accounts for the first sample separately.", base.Add(3*time.Second), nil)
	resolved := Evaluate([]Record{claim, confirm, refute, rebuttal}, "ISSUE1")
	assert.Empty(t, resolved.OpenRefutations)
	require.Len(t, resolved.Confirmed, 1)
	assert.Equal(t, "c:9g6001", resolved.Confirmed[0].Comment)

	// Redacting the rebuttal reopens the dispute. Redacting the objection
	// keeps the dispute open but removes its value as evidence.
	rebuttal.Body = "[redacted]"
	reopened := Evaluate([]Record{claim, confirm, refute, rebuttal}, "ISSUE1")
	assert.Empty(t, reopened.Confirmed)
	assert.Equal(t, []string{refute.Handle}, reopened.Claims[claim.Handle].IndependentRefutations)

	refute.Body = "ok"
	redacted := Evaluate([]Record{claim, confirm, refute}, "ISSUE1")
	assert.Empty(t, redacted.Confirmed)
	assert.Equal(t, []string{refute.Handle}, redacted.Claims[claim.Handle].OpenRefutations)
	assert.Empty(t, redacted.Claims[claim.Handle].IndependentRefutations)

	// Superseding the claim makes it ineligible.
	supersede := makeVerdictRecord("01ARZ3NDEKTSV4RRFFQ69G6005", "ISSUE1", "alice", "", claim.UID, "supersede", "replaced", base.Add(4*time.Second), nil)
	afterSupersede := Evaluate([]Record{claim, confirm, supersede}, "ISSUE1")
	assert.Empty(t, afterSupersede.Confirmed)
	assert.False(t, afterSupersede.Claims["c:9g6001"].Eligible)
}

func TestEvaluate_RedactedVerdictReplyNotEligibleClaim(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	// Simulates a confirm reply whose target was redacted by issue scope:
	// ReplyKind is cleared, OriginalReplyKind preserves "confirm".
	redactedReply := makeVerdictRecord("01ARZ3NDEKTSV4RRFFQ69G7001", "ISSUE1", "bob", "", "", "", "looks good", base, nil)
	redactedReply.OriginalReplyKind = "confirm"
	confirmOfReply := makeVerdictRecord("01ARZ3NDEKTSV4RRFFQ69G7002", "ISSUE1", "carol", "", redactedReply.UID, "confirm", confirmationBody, base.Add(time.Second), nil)

	v := Evaluate([]Record{redactedReply, confirmOfReply}, "ISSUE1")
	assert.False(t, v.Claims["c:9g7001"].Eligible)
	assert.Empty(t, v.Confirmed)

	// Project redacting a hidden cross-project target must also preserve OriginalReplyKind.
	hiddenTargetUID := "01ARZ3NDEKTSV4RRFFQ69G7999"
	crossProjectReply := makeVerdictRecord("01ARZ3NDEKTSV4RRFFQ69G7003", "ISSUE1", "bob", "", hiddenTargetUID, "confirm", confirmationBody, base, nil)
	confirmOfCross := makeVerdictRecord("01ARZ3NDEKTSV4RRFFQ69G7004", "ISSUE1", "carol", "", crossProjectReply.UID, "confirm", confirmationBody, base.Add(time.Second), nil)
	projected := Project([]Record{crossProjectReply, confirmOfCross}, map[string]TargetState{
		hiddenTargetUID: {Status: "hidden"},
	})
	assert.Empty(t, projected[0].ReplyToUID)
	assert.Empty(t, projected[0].ReplyKind)
	assert.Equal(t, "confirm", projected[0].OriginalReplyKind)
	vHidden := Evaluate(projected, "ISSUE1")
	assert.False(t, vHidden.Claims["c:9g7003"].Eligible)
	assert.Empty(t, vHidden.Confirmed)
}

func TestEvaluate_VerifiedAccountIndependence(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	// Case 1: Two different verified accounts sharing the same display Author label
	// count as independent principals.
	claim := makeVerdictRecord("01ARZ3NDEKTSV4RRFFQ69G8001", "ISSUE1", "alice", "", "", "", "claim body", base, nil)
	claim.AttributionView = db.AttributionView{
		AccountableActor: "acct-1",
		SourceActor:      "alice",
		AuthorityUID:     "01AUTH00000000000000000001",
		Verification:     "verified",
	}
	otherAcctSameLabel := makeVerdictRecord("01ARZ3NDEKTSV4RRFFQ69G8002", "ISSUE1", "alice", "", claim.UID, "confirm", confirmationBody, base.Add(time.Second), nil)
	otherAcctSameLabel.AttributionView = db.AttributionView{
		AccountableActor: "acct-2",
		SourceActor:      "alice",
		AuthorityUID:     "01AUTH00000000000000000001",
		Verification:     "verified",
	}
	v := Evaluate([]Record{claim, otherAcctSameLabel}, "ISSUE1")
	require.Len(t, v.Confirmed, 1)
	assert.Equal(t, []string{"c:9g8002"}, v.Claims["c:9g8001"].Confirmations)

	// Case 2: Same verified account using different Author labels across servers
	// is rejected as self-confirmation (even if unsigned Comment.Teammate differs).
	sameAcctDiffLabel := makeVerdictRecord("01ARZ3NDEKTSV4RRFFQ69G8003", "ISSUE1", "alice-laptop", "spoofed-teammate", claim.UID, "confirm", confirmationBody, base.Add(2*time.Second), nil)
	sameAcctDiffLabel.AttributionView = db.AttributionView{
		AccountableActor: "acct-1",
		SourceActor:      "alice-laptop",
		Teammate:         "",
		AuthorityUID:     "01AUTH00000000000000000001",
		Verification:     "verified",
	}
	vSelf := Evaluate([]Record{claim, sameAcctDiffLabel}, "ISSUE1")
	assert.Empty(t, vSelf.Confirmed)
	assert.Empty(t, vSelf.Claims["c:9g8001"].Confirmations)

	// Case 3: Same verified account with a distinct verified teammate counts as independent.
	sameAcctOtherTeammate := makeVerdictRecord("01ARZ3NDEKTSV4RRFFQ69G8004", "ISSUE1", "alice-laptop", "reviewer", claim.UID, "confirm", confirmationBody, base.Add(3*time.Second), nil)
	sameAcctOtherTeammate.AttributionView = db.AttributionView{
		AccountableActor: "acct-1",
		SourceActor:      "alice-laptop",
		Teammate:         "reviewer",
		AuthorityUID:     "01AUTH00000000000000000001",
		Verification:     "verified",
	}
	vTeammate := Evaluate([]Record{claim, sameAcctOtherTeammate}, "ISSUE1")
	require.Len(t, vTeammate.Confirmed, 1)
	assert.Equal(t, []string{"c:9g8004"}, vTeammate.Claims["c:9g8001"].Confirmations)

	// Case 4: Same accountable actor string under different authorities is independent.
	otherAuthority := makeVerdictRecord("01ARZ3NDEKTSV4RRFFQ69G8005", "ISSUE1", "alice", "", claim.UID, "confirm", confirmationBody, base.Add(4*time.Second), nil)
	otherAuthority.AttributionView = db.AttributionView{
		AccountableActor: "acct-1",
		SourceActor:      "alice",
		AuthorityUID:     "01AUTH00000000000000000002",
		Verification:     "verified",
	}
	vAuth := Evaluate([]Record{claim, otherAuthority}, "ISSUE1")
	require.Len(t, vAuth.Confirmed, 1)
	assert.Equal(t, []string{"c:9g8005"}, vAuth.Claims["c:9g8001"].Confirmations)
}
