package commentref

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

// The close-verification contract requires independent principals and explicit
// dispute resolution; a later confirmation never erases a refutation.
func TestVerdicts(t *testing.T) {
	claim := graphRecord(1, "issue", "", "")
	confirm := graphRecord(2, "other", claim.UID, "confirm")
	confirm.Teammate = "reviewer"
	refute := graphRecord(3, "other", claim.UID, "refute")
	rebuttal := graphRecord(4, "other", refute.UID, "refute")
	reopened := graphRecord(5, "other", rebuttal.UID, "refute")
	for _, tc := range []struct {
		name            string
		rows            []Record
		confirmed, open int
	}{
		{"empty", nil, 0, 0}, {"self", []Record{claim, graphRecord(2, "issue", claim.UID, "confirm")}, 0, 0},
		{"teammate", []Record{claim, confirm}, 1, 0},
		{"conflict", []Record{claim, refute, confirm}, 0, 1},
		{"rebuttal", []Record{claim, refute, rebuttal}, 0, 0},
		{"reopened", []Record{claim, refute, rebuttal, reopened}, 0, 1},
		{"replaced claim", []Record{claim, refute, graphRecord(6, "other", claim.UID, "supersede")}, 0, 0},
		{"withdrawn refutation", []Record{claim, refute, graphRecord(6, "other", refute.UID, "supersede")}, 0, 0},
		{"other target", []Record{graphRecord(1, "other", "", ""), refute}, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := Evaluate(tc.rows, "issue", nil)
			require.Len(t, v.Confirmed, tc.confirmed)
			require.Len(t, v.OpenRefutations, tc.open)
		})
	}
	v := Evaluate([]Record{claim, confirm, refute}, "issue", func(uid string) bool { return uid != refute.UID && uid != confirm.UID })
	require.Empty(t, v.Confirmed)
	require.Empty(t, v.OpenRefutations)
	require.Equal(t, 2, v.Redacted)
}

func TestVerdictEligibilitySurvivesTargetRedaction(t *testing.T) {
	for _, kind := range []string{"confirm", "refute"} {
		t.Run(kind, func(t *testing.T) {
			target := graphRecord(1, "hidden", "", "")
			verdict := graphRecord(2, "visible", target.UID, kind)
			confirmation := graphRecord(3, "visible", verdict.UID, "confirm")
			confirmation.Author = "reviewer"
			rows := Project([]Record{verdict, confirmation}, map[string]TargetState{target.UID: {Status: "hidden"}})
			require.Empty(t, rows[0].ReplyKind, "response fields still redact the hidden edge")
			v := Evaluate(rows, "visible", nil)
			require.False(t, v.Claims[rows[0].Handle].Eligible)
			require.Empty(t, v.Confirmed)
		})
	}
}

func TestConfirmationEditOrdering(t *testing.T) {
	base := time.Unix(100, 123_000_000)
	for _, tc := range []struct {
		name               string
		edit, confirmation time.Time
		counts             bool
	}{
		{"same millisecond equal", base, base, false},
		{"same millisecond finer confirmation", base, base.Add(500 * time.Microsecond), false},
		{"next millisecond", base, base.Add(time.Millisecond), true},
		{"precise before", base.Add(600 * time.Microsecond), base.Add(500 * time.Microsecond), false},
		{"precise after", base.Add(600 * time.Microsecond), base.Add(700 * time.Microsecond), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claim := graphRecord(1, "issue", "", "")
			claim.EditedAt = &tc.edit
			review := graphRecord(2, "issue", claim.UID, "confirm")
			review.Author = "reviewer"
			review.CreatedAt = tc.confirmation
			v := Evaluate([]Record{claim, review}, "issue", nil)
			require.Equal(t, tc.counts, len(v.Confirmed) == 1)
		})
	}
}

func TestVerdictsLocalRebuttalDoesNotBecomeNewBlocker(t *testing.T) {
	claim := graphRecord(1, "issue", "", "")
	r := graphRecord(2, "issue", claim.UID, "refute")
	b := graphRecord(3, "issue", r.UID, "refute")
	require.Empty(t, Evaluate([]Record{claim, r, b}, "issue", nil).OpenRefutations)
}

func TestVerdictsRedactedRefutationDoesNotMakeRebuttalIndependentBlocker(t *testing.T) {
	hiddenTarget := graphRecord(1, "hidden", "", "")
	refutation := graphRecord(2, "issue", hiddenTarget.UID, "refute")
	rebuttal := graphRecord(3, "issue", refutation.UID, "refute")
	rows := Project([]Record{refutation, rebuttal}, map[string]TargetState{
		hiddenTarget.UID: {Status: "hidden"},
	})
	require.Empty(t, rows[0].ReplyKind)
	require.Equal(t, "refute", rows[0].OriginalReplyKind)
	require.Empty(t, Evaluate(rows, "issue", nil).OpenRefutations,
		"a rebuttal answers the original dispute instead of blocking the issue independently")
}

func TestVerdictsBoundedAndCyclic(t *testing.T) {
	claim := graphRecord(1, "issue", "", "")
	rows := []Record{claim}
	// Ten alternating refutations would answer the first one; only the depth
	// bound leaves it open.
	for n := 2; n < 12; n++ {
		rows = append(rows, graphRecord(n, "other", rows[len(rows)-1].UID, "refute"))
	}
	require.Len(t, Evaluate(rows, "issue", nil).OpenRefutations, 1, "depth exhaustion must not resolve a dispute")

	// Two refutations in the selected issue answer each other, so evaluating
	// either one walks the cycle.
	first := graphRecord(20, "issue", "", "refute")
	second := graphRecord(21, "issue", first.UID, "refute")
	first.ReplyToUID = second.UID
	var cyclic Verification
	require.NotPanics(t, func() { cyclic = Evaluate([]Record{first, second}, "issue", nil) })
	require.Len(t, cyclic.Claims, 2)
	for handle, verdict := range cyclic.Claims {
		require.Len(t, verdict.OpenRefutations, 1, "a cyclic dispute stays open for %s", handle)
	}
}

func TestVerdictsConfirmationAndOrderProperties(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		count := hegel.Draw(ht, hegel.Integers(1, 80))
		claim := graphRecord(1, "issue", "", "")
		r := graphRecord(2, "other", claim.UID, "refute")
		rows := []Record{claim, r}
		for n := range count {
			c := graphRecord(n+3, "other", claim.UID, "confirm")
			c.Teammate = "reviewer"
			rows = append(rows, c)
		}
		before := Evaluate(rows, "issue", nil)
		require.Len(ht, before.OpenRefutations, 1)
		require.Empty(ht, before.Confirmed)
		clean := Evaluate(append([]Record{claim}, rows[2:]...), "issue", nil)
		require.Equal(ht, count, clean.Confirmed[0].Confirmations)
		for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
			rows[i], rows[j] = rows[j], rows[i]
		}
		require.Equal(ht, before, Evaluate(rows, "issue", nil))
	}, hegel.WithTestCases(30), hegel.WithDatabase(t.TempDir()))
}

// H2: the confirmation must still certify the current text and remain live.
func TestVerdictsConfirmationLifecycle(t *testing.T) {
	for _, state := range []string{"edited", "confirmation withdrawn", "claim replaced", "withdrawal superseded", "edited refutation"} {
		t.Run(state, func(t *testing.T) {
			claim := graphRecord(1, "issue", "", "")
			c := graphRecord(2, "other", claim.UID, "confirm")
			c.Teammate = "reviewer"
			rows := []Record{claim, c}
			switch state {
			case "edited":
				edited := time.Unix(3, 0)
				rows[0].EditedAt = &edited
			case "confirmation withdrawn", "withdrawal superseded":
				withdraw := graphRecord(3, "other", c.UID, "supersede")
				rows = append(rows, withdraw)
				if state == "withdrawal superseded" {
					rows = append(rows, graphRecord(4, "other", withdraw.UID, "supersede"))
				}
			case "claim replaced":
				rows = append(rows, graphRecord(3, "issue", claim.UID, "supersede"))
			case "edited refutation":
				r := graphRecord(3, "other", claim.UID, "refute")
				rows = append(rows, r)
				edited := time.Unix(4, 0)
				rows[0].EditedAt = &edited
			}
			v := Evaluate(rows, "issue", nil)
			require.Empty(t, v.Confirmed)
			if state == "edited refutation" {
				require.Len(t, v.OpenRefutations, 1, "editing text never dismisses a dispute")
			}
		})
	}
}
