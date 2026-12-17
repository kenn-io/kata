package mcpserver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestBriefRespectsScopeAndLinkDirection(t *testing.T) {
	store, _, session, source, target, excluded, issue := mcpFixedScopeFixture(t)
	link := func(project db.Project, title, kind string, incoming bool) {
		t.Helper()
		peer, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: title, Body: title + " body", Author: "worker"})
		require.NoError(t, err)
		from, to := issue.ID, peer.ID
		if incoming {
			from, to = to, from
		}
		_, err = store.CreateLink(t.Context(), db.CreateLinkParams{FromIssueID: from, ToIssueID: to, Type: kind, Author: "worker"})
		require.NoError(t, err)
	}
	link(target, "parent spec", "parent", false)
	link(source, "blocking task", "blocks", true)
	link(source, "downstream", "blocks", false)
	link(excluded, "outside", "related", false)
	args := map[string]any{"ref": source.Name + "#" + issue.ShortID}
	packet := callWorkflowTool(t, session, "kata_brief", args)
	details := packet["context"].(map[string]any)
	require.Len(t, details["issues"], 2)
	raw := string(mustJSON(t, details))
	require.Contains(t, raw, "parent spec body")
	require.Contains(t, raw, "blocking task")
	require.NotContains(t, raw, "blocking task body")
	require.NotContains(t, raw, "downstream")
	require.NotContains(t, string(mustJSON(t, packet)), "outside")
	require.Contains(t, details["guidance"], "kata_close")
	delete(packet, "context")
	require.Equal(t, callWorkflowTool(t, session, "kata_show", args), packet)
}
