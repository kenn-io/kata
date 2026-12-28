package tui

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/mattn/go-runewidth"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/commentref"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/tui/tuiclient"
)

func TestDetailCreationAttribution(t *testing.T) {
	for _, state := range []string{"verified", "pending", "legacy"} {
		t.Run(state, func(t *testing.T) {
			var issue tuiclient.Issue
			require.NoError(t, json.Unmarshal([]byte(`{"short_id":"abc1","title":"Example issue","status":"open","author":"source-agent","source_actor":"source-agent","teammate":"example-worker","verification":"`+state+`","accountable_actor":"member-one"}`), &issue))
			model := detailModel{issue: &issue}
			text := stripANSI(strings.Join(model.documentHeader(80, viewChrome{}), "\n"))
			requireCreationLine(t, text, state)
			require.Contains(t, text, "source-agent / example-worker")
			if state == "verified" {
				require.Contains(t, text, "accountable: member-one")
			} else {
				require.NotContains(t, text, "member-one")
			}

			var comment tuiclient.CommentEntry
			require.NoError(t, json.Unmarshal([]byte(`{"author":"comment-agent","source_actor":"comment-agent","teammate":"comment-worker","verification":"`+state+`","accountable_actor":"member-two","body":"Example comment"}`), &comment))
			chunks := commentChunks([]tuiclient.CommentEntry{comment}, 80, 0, tabState{})
			text = stripANSI(strings.Join(chunks[0].lines, "\n"))
			requireCreationLine(t, text, state)
			require.Contains(t, text, "comment-agent / comment-worker")
			if state == "verified" {
				require.Contains(t, text, "accountable: member-two")
			} else {
				require.NotContains(t, text, "member-two")
			}

			for _, line := range model.documentHeader(30, viewChrome{}) {
				require.LessOrEqual(t, runewidth.StringWidth(stripANSI(line)), 32)
			}
			for _, line := range commentChunks([]tuiclient.CommentEntry{comment}, 32, 0, tabState{})[0].lines {
				require.LessOrEqual(t, runewidth.StringWidth(stripANSI(line)), 32)
			}
		})
	}
}

// Legacy records have no creation proof to report; the line only appears for
// verified and pending records.
func requireCreationLine(t *testing.T, text, state string) {
	t.Helper()
	if state == "legacy" {
		require.NotContains(t, text, "creation:")
		return
	}
	require.Contains(t, text, "creation: "+state)
}

// A legacy record whose author and source match and that has no owner shows
// only its source label.
func TestDetailLegacyCreationAttributionOmitsCreationLine(t *testing.T) {
	issue := tuiclient.Issue{ShortID: "abc1", Title: "Example issue", Status: "open", Author: "source-agent",
		Verification: "legacy", SourceActor: "source-agent"}
	model := detailModel{issue: &issue}
	text := stripANSI(strings.Join(model.documentHeader(80, viewChrome{}), "\n"))
	require.NotContains(t, text, "creation:")
	require.Contains(t, text, "source: source-agent")

	comment := tuiclient.CommentEntry{Author: "source-agent", Body: "Example comment", Verification: "legacy", SourceActor: "source-agent"}
	text = stripANSI(strings.Join(commentChunks([]tuiclient.CommentEntry{comment}, 80, 0, tabState{})[0].lines, "\n"))
	require.NotContains(t, text, "creation:")
	require.Contains(t, text, "source: source-agent")
}

func TestDetailCreationAttributionPage(t *testing.T) {
	defer snapshotInit(t)()
	model := detailModel{
		issue: &tuiclient.Issue{ShortID: "abc1", Title: "Example issue", Status: "open", Author: "source-agent",
			CreatedAt: snapshotFixedNow, UpdatedAt: snapshotFixedNow,
			Verification: "verified", AccountableActor: "member-one", SourceActor: "source-agent", Teammate: "example-worker"},
		comments: []tuiclient.CommentEntry{{Author: "comment-agent", Teammate: "comment-worker", Body: "Example comment", CreatedAt: snapshotFixedNow,
			Verification: "pending", SourceActor: "comment-agent"}},
		activeTab: tabComments,
	}
	for _, width := range []int{80, 32} {
		page := stripANSI(model.View(width, 50, viewChrome{scope: scope{projectName: "example-project"}, version: "dev"}))
		assertLineCount(t, page, 50)
		assertLinesFitWidth(t, page, width)
		require.Contains(t, page, "creation: verified")
		require.Contains(t, page, "accountable: member-one")
		require.Contains(t, page, "creation: pending")
		require.Contains(t, page, "Example comment")
		t.Logf("%d-column detail page:\n%s", width, page)
	}
}

func TestCreationAttributionDoesNotInventProofAndSanitizesLabels(t *testing.T) {
	require.Empty(t, creationAttributionLines(db.AttributionView{}, "source-agent", "example-worker", 80))
	lines := creationAttributionLines(db.AttributionView{
		Verification: "unknown", AccountableActor: "unverified-account", SourceActor: "source\x1b[2J-agent\n",
	}, "", "example\tworker", 80)
	text := strings.Join(lines, "\n")
	require.NotContains(t, text, "creation:")
	require.Contains(t, text, "source: source")
	require.NotContains(t, text, "unverified-account")
	require.NotContains(t, text, "\x1b")
	require.NotContains(t, text, "\t")
}

// Federated authors carry a connection suffix in storage; the detail pane
// shows the name while the stored author stays raw.
func TestDetailFederatedAuthorDisplay(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	const suffix = " [member:" + id + "; enrollment:" + id + "]"
	issue := tuiclient.Issue{ShortID: "abc1", Title: "Example issue", Status: "open", Author: "Ana" + suffix,
		Verification: "pending", SourceActor: "Ana" + suffix}
	model := detailModel{issue: &issue}
	text := stripANSI(strings.Join(model.documentHeader(200, viewChrome{}), "\n"))
	require.Contains(t, text, "authored by Ana")
	require.Contains(t, text, "source: Ana")
	require.NotContains(t, text, "member:")

	comment := tuiclient.CommentEntry{Author: "Bo" + suffix, Teammate: "worker", Body: "Example comment",
		Verification: "pending", SourceActor: "Bo" + suffix,
		Reply: &commentref.Link{Kind: "reply", Handle: "c1", Author: "Cy" + suffix}}
	text = stripANSI(strings.Join(commentChunks([]tuiclient.CommentEntry{comment}, 200, 0, tabState{})[0].lines, "\n"))
	require.Contains(t, text, "Bo / worker")
	require.Contains(t, text, "by Cy")
	require.NotContains(t, text, "member:")

	require.Equal(t, "c1  Cy  ", commentEvidenceHeader(commentref.Link{Handle: "c1", Author: "Cy" + suffix})[:8])
	link := tuiclient.LinkEntry{Type: "blocks", Author: "Dee" + suffix}
	text = stripANSI(strings.Join(linkChunks([]tuiclient.LinkEntry{link}, 200, 0, tabState{})[0].lines, "\n"))
	require.Contains(t, text, "by Dee @")
}

// Verified accountable actors and event actors can carry the federated suffix;
// their labels show the name.
func TestDetailFederatedAccountableAndEventActorDisplay(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	const actor = "Ana [member:" + id + "; enrollment:" + id + "]"
	text := strings.Join(creationAttributionLines(db.AttributionView{
		Verification: "verified", AccountableActor: actor, SourceActor: "worker-agent",
	}, "", "", 200), "\n")
	require.Contains(t, text, "accountable: Ana")
	require.NotContains(t, text, "member:")

	lines := eventChunkLines(tuiclient.EventLogEntry{Type: "issue.commented", Actor: actor,
		Payload: map[string]any{"comment_id": float64(7)}}, 0, false, nil)
	require.Len(t, lines, 1)
	require.Contains(t, lines[0], " Ana — added comment")
	require.NotContains(t, lines[0], "member:")
}
