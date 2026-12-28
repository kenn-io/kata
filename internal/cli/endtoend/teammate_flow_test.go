package endtoend

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
)

func TestTeammateFlowSharedIssueAndChildHandoff(t *testing.T) {
	env, dir, pid, parent := realdaemon.SetupWorkspaceWithIssue(t, "shared goal")
	initial, err := env.DB.IssueByShortID(t.Context(), pid, parent, db.IncludeDeletedNo)
	require.NoError(t, err)
	for _, handle := range []string{"teammate-1", "teammate-2"} {
		t.Setenv("KATA_TEAMMATE", handle)
		realdaemon.RunCLIAs(t, env, dir, "coordinator", "comment", parent, "--body", "Progress from "+handle)
	}
	comments, err := env.DB.CommentsByIssue(t.Context(), initial.ID)
	require.NoError(t, err)
	require.Len(t, comments, 2)
	// Marshal storage results to check the public fields rather than a CLI-only label.
	encoded, err := json.Marshal(comments)
	require.NoError(t, err)
	var attributed []map[string]any
	require.NoError(t, json.Unmarshal(encoded, &attributed))
	for i, handle := range []string{"teammate-1", "teammate-2"} {
		assert.Equal(t, "coordinator", attributed[i]["author"])
		assert.Equal(t, handle, attributed[i]["teammate"])
		assert.NotEmpty(t, attributed[i]["uid"])
		assert.NotEmpty(t, attributed[i]["created_at"])
	}
	after, err := env.DB.IssueByID(t.Context(), initial.ID)
	require.NoError(t, err)
	assert.Equal(t, initial.Author, after.Author)
	assert.Equal(t, initial.Owner, after.Owner)
	assert.JSONEq(t, string(initial.Metadata), string(after.Metadata))

	createArgs := []string{"create", "delegated investigation", "--parent", parent, "--idempotency-key", "teammate-flow-child", "--json"}
	var child struct {
		Issue db.Issue `json:"issue"`
	}
	require.NoError(t, json.Unmarshal([]byte(realdaemon.RunCLIAs(t, env, dir, "coordinator", createArgs...)), &child))
	var retry struct {
		Issue db.Issue `json:"issue"`
	}
	require.NoError(t, json.Unmarshal([]byte(realdaemon.RunCLIAs(t, env, dir, "coordinator", createArgs...)), &retry))
	assert.Equal(t, child.Issue.UID, retry.Issue.UID)
	assert.Equal(t, "coordinator", child.Issue.Author)
	var metadata map[string]any
	require.NoError(t, json.Unmarshal([]byte(child.Issue.Metadata), &metadata))
	assert.Equal(t, "teammate-2", metadata["teammate"])
	links, err := env.DB.LinksByIssue(t.Context(), child.Issue.ID)
	require.NoError(t, err)
	require.Len(t, links, 1)
	assert.Equal(t, "parent", links[0].Type)
	assert.Equal(t, child.Issue.ID, links[0].FromIssueID)
	assert.Equal(t, initial.ID, links[0].ToIssueID)

	realdaemon.RunCLIAs(t, env, dir, "coordinator", "notify", parent, "--to", "coordinator/teammate-1", "--message", "Please check my investigation")
	t.Setenv("KATA_TEAMMATE", "teammate-1")
	realdaemon.RunCLIAs(t, env, dir, "coordinator", "notify", parent, "--to", "coordinator/teammate-2", "--message", "Please check my reproduction")
	type inbox struct {
		Requests []struct {
			Teammate string `json:"teammate"`
		} `json:"requests"`
	}
	read := func(recipient string) inbox {
		t.Helper()
		var result inbox
		require.NoError(t, json.Unmarshal([]byte(realdaemon.RunCLI(t, env, dir, "inbox", "--for", recipient, "--json")), &result))
		return result
	}
	first, second := read("coordinator/teammate-1"), read("coordinator/teammate-2")
	require.Len(t, first.Requests, 1)
	require.Len(t, second.Requests, 1)
	assert.Equal(t, "teammate-2", first.Requests[0].Teammate)
	assert.Equal(t, "teammate-1", second.Requests[0].Teammate)
	assert.Empty(t, read("coordinator").Requests)
	realdaemon.RunCLI(t, env, dir, "notify", parent, "--to", "coordinator/teammate-1", "--clear")
	assert.Empty(t, read("coordinator/teammate-1").Requests)
	assert.Len(t, read("coordinator/teammate-2").Requests, 1)
}

func TestTeammateInferredContribution(t *testing.T) {
	env, dir, pid, ref := realdaemon.SetupWorkspaceWithIssue(t, "Session attribution")
	t.Setenv("CODEX_THREAD_ID", "00000000-0000-4000-8000-000000000002")
	realdaemon.RunCLIAs(t, env, dir, "alice", "comment", ref, "--body", "Reviewed the change")

	issue := realdaemon.FetchIssueViaHTTPWithComments(t, env, pid, ref)
	require.Len(t, issue.Comments, 1)
	require.Empty(t, issue.Comments[0].Teammate)
	require.Contains(t, realdaemon.RunCLI(t, env, dir, "show", ref), "alice / codex")
	realdaemon.RunCLIAs(t, env, dir, "alice", "meta", "set", ref, "work.attention", "ok")

	var created struct {
		Issue db.Issue `json:"issue"`
	}
	require.NoError(t, json.Unmarshal([]byte(realdaemon.RunCLIAs(t, env, dir, "alice", "--json", "create", "Inferred creation", "--body", "Fixture")), &created))
	var metadata map[string]any
	require.NoError(t, json.Unmarshal([]byte(created.Issue.Metadata), &metadata))
	require.NotContains(t, metadata, "teammate")
	events, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: pid, Limit: 100})
	require.NoError(t, err)
	seen := map[string]bool{}
	for _, event := range events {
		if event.Type == "issue.commented" || (event.Actor == "alice" && (event.Type == "issue.created" || event.Type == "issue.metadata_updated")) {
			var payload map[string]any
			require.NoError(t, json.Unmarshal([]byte(event.Payload), &payload))
			require.Equal(t, "codex", payload["attributed_teammate"], event.Type)
			seen[event.Type] = true
		}
	}
	require.Equal(t, map[string]bool{"issue.commented": true, "issue.created": true, "issue.metadata_updated": true}, seen)

	// A request from the inferred session still routes the answer to alice.
	target := issue.Comments[0].UID
	realdaemon.RunCLIAs(t, env, dir, "alice", "notify", ref, "--to", "bob", "--re", target, "--message", "Please check")
	realdaemon.RunCLIAs(t, env, dir, "bob", "comment", ref, "--reply", target, "--body", "Checked the change")
	current, err := env.DB.IssueByShortID(t.Context(), pid, ref, db.IncludeDeletedNo)
	require.NoError(t, err)
	slots := notificationMetadata(t, []byte(current.Metadata))
	var reply notification.Value
	require.NoError(t, json.Unmarshal([]byte(slots[notification.MetadataKey("alice")]), &reply))
	require.Equal(t, "bob", reply.From)
	require.Empty(t, reply.Teammate)
	require.NotContains(t, slots, notification.MetadataKey("alice/codex"))
}

func TestTeammateInterruptedCloseContribution(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		env        *string
	}{
		{"explicit", "reviewer-1", new("reviewer-1")},
		{"suppressed", "", new("")},
		{"inferred", "codex", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, dir, pid, ref := realdaemon.SetupWorkspaceWithIssue(t, "Retained close")
			t.Setenv("CODEX_THREAD_ID", "00000000-0000-4000-8000-000000000001")
			if tc.env != nil {
				t.Setenv("KATA_TEAMMATE", *tc.env)
			}
			args := []string{"close", ref, "--done", "--message", "Implemented the requested behavior and ran focused tests.", "--test", "go test ./internal/example", "--idempotency-key", "retained-close"}
			// Recreate the committed-close / missing-followup state of an interrupted command.
			realdaemon.RunCLI(t, env, dir, args...)
			t.Setenv("KATA_TEAMMATE", "new-worker")
			realdaemon.RunCLI(t, env, dir, append(args, "--comment", "Recovered followup")...)
			events, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: pid, Limit: 100})
			require.NoError(t, err)
			var found bool
			for _, event := range events {
				if event.Type != "issue.commented" {
					continue
				}
				found = true
				var payload map[string]any
				require.NoError(t, json.Unmarshal([]byte(event.Payload), &payload))
				require.Equal(t, tc.want, payload["attributed_teammate"])
				require.Equal(t, "new-worker", payload["teammate"], "explicit comment addressing remains main's")
			}
			require.True(t, found)
		})
	}
}
