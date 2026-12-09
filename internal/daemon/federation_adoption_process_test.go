package daemon_test

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/jsonl"
)

// TestRelayAdoptionProcesses exercises adoption through independent CLI and daemon processes.
func TestRelayAdoptionProcesses(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs isolated hub and source processes")
	}
	binary := buildRelayProcessCLI(t)
	hubHome, sourceHome := relayProcessHome(t), relayProcessHome(t)
	bootstrap, account, sourceAccount := relayProcessToken(t), relayProcessToken(t), relayProcessToken(t)
	sourceOwner := relayProcessToken(t)
	hubStore, err := sqlitestore.Open(t.Context(), filepath.Join(hubHome, "kata.db"))
	require.NoError(t, err)
	_, _, err = hubStore.CreateAPIToken(t.Context(), db.CreateAPITokenParams{Actor: "publishing-account", AdminActor: "scratch-owner", PlaintextToken: account})
	require.NoError(t, err)
	hubUID := hubStore.InstanceUID()
	require.NoError(t, hubStore.Close())
	writeRelayProcessConfig(t, hubHome, fmt.Sprintf("[auth]\ntoken = %q\nrequire_token_identity = true\n", bootstrap))
	hub := startRelayProcess(t, binary, hubHome)
	original := seedRelayProcessSource(t, sourceHome, hubUID, sourceAccount)
	writeRelayProcessConfig(t, sourceHome, fmt.Sprintf("[auth]\ntoken = %q\nrequire_token_identity = true\n[[daemon]]\nname = \"selected-hub\"\nurl = %q\ntoken = %q\n", sourceOwner, hub.url, account))
	source := startRelayProcess(t, binary, sourceHome)
	source.ownerToken = sourceOwner
	output, err := source.cli("federation", "bridge", "connect", "--project", original.ProjectName, "--hub-daemon", "selected-hub", "--hub-project", original.ProjectName, "--adopt-existing", "--serve-downstream", "--as", "local-member", "--json")
	require.NoError(t, err, "ordinary-account adoption: %s", output)
	awaitRelayProcess(t, "source cutover", func() error {
		state := source.bridgeStatus(original.ProjectName)
		if state.State != "connected" || state.SourcePaused {
			return fmt.Errorf("bridge state %s, paused=%t", state.State, state.SourcePaused)
		}
		return nil
	})
	project, found := hub.projectByUID(original.ProjectUID, account)
	require.True(t, found)
	require.Equal(t, original.ProjectName, project.Name)

	// Inspect the hub's committed records after the independent daemons finish
	// cutover, including the original history and edited comment.
	hubRead, err := sqlitestore.Open(t.Context(), filepath.Join(hubHome, "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, hubRead.Close()) })
	published, err := hubRead.ProjectByUID(t.Context(), original.ProjectUID)
	require.NoError(t, err)
	for _, record := range original.Records {
		switch r := record.(type) {
		case *db.IssueExport:
			issue, err := hubRead.IssueByUID(t.Context(), r.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			require.Equal(t, r.Title, issue.Title)
			require.Equal(t, r.Author, issue.Author)
		case *db.EventExport:
			events, err := hubRead.EventsByUIDs(t.Context(), published.ID, []string{r.UID})
			require.NoError(t, err)
			require.Len(t, events, 1)
			require.Equal(t, r.ContentHash, events[0].ContentHash)
			require.Equal(t, r.Actor, events[0].Actor)
		}
	}
	issue, err := hubRead.IssueByUID(t.Context(), "01K00000000000000000000002", db.IncludeDeletedYes)
	require.NoError(t, err)
	comments, err := hubRead.CommentsByIssue(t.Context(), issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 3)
	require.Equal(t, "Reply edited before publication", comments[1].Body)
	require.Equal(t, "Retained source comment", comments[2].Body)

	state := source.bridgeStatus(original.ProjectName)
	require.NotNil(t, state.Relay)
	require.True(t, state.Relay.ServeDownstream)
}

func seedRelayProcessSource(t *testing.T, home, targetUID, sourceAccount string) db.FederationPublication {
	t.Helper()
	store, err := sqlitestore.Open(t.Context(), filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	// Reuse the native portable fixture's valid six-character UID suffixes,
	// two original authors, reply/edit lineage, labels, links and future HLC.
	fixture := dbtest.PublicationFixture(t, targetUID)
	require.NoError(t, store.ImportReplay(t.Context(), fixture.Records, db.ImportOptions{NewInstance: true, RequireFreshTarget: true}))
	_, _, err = store.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		Actor: "local-member", AdminActor: "scratch-owner", PlaintextToken: sourceAccount,
	})
	require.NoError(t, err)
	project, err := store.ProjectByUID(t.Context(), fixture.ProjectUID)
	require.NoError(t, err)
	_, _, _, err = store.RenameProjectAndEvent(t.Context(), project.ID, "source-project", "original-author")
	require.NoError(t, err)
	first, err := store.IssueByUID(t.Context(), "01K00000000000000000000002", db.IncludeDeletedYes)
	require.NoError(t, err)
	_, _, err = store.CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: first.ID, Author: "third-author", Teammate: "build-worker", Body: "Retained source comment",
		ReplyToUID: "01K00000000000000000000006", ReplyKind: "reply", ValidateReply: true,
	})
	require.NoError(t, err)
	_, _, _, err = store.EditComment(t.Context(), db.EditCommentParams{
		IssueID: first.ID, CommentUID: "01K00000000000000000000007", Actor: "reply-author", Body: "Reply edited before publication",
	})
	require.NoError(t, err)
	deleted, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Retained tombstone", Author: "other-author"})
	require.NoError(t, err)
	_, _, _, err = store.SoftDeleteIssue(t.Context(), deleted.ID, "other-author", "")
	require.NoError(t, err)
	publication, err := jsonl.CaptureFederationPublication(t.Context(), store, project.ID, db.FederationPublication{
		OperationUID: fixture.OperationUID, SourceInstanceUID: store.InstanceUID(),
		TargetInstanceUID: targetUID, ProjectUID: project.UID, ProjectName: "source-project",
	})
	require.NoError(t, err, "process fixture must satisfy the closed publication contract before starting adoption")
	var renamed bool
	for _, record := range publication.Records {
		if event, ok := record.(*db.EventExport); ok && event.Type == "project.renamed" {
			renamed = true
		}
	}
	require.True(t, renamed, "fixture must prove host-local rename history survives on source and published hub")
	return publication
}

func (p *relayProcess) projectByUID(uid, token string) (api.ProjectOut, bool) {
	status, raw := p.get("/api/v1/projects", token)
	require.Equal(p.t, http.StatusOK, status, "%s", raw)
	var projects api.ListProjectsResponse
	require.NoError(p.t, json.Unmarshal(raw, &projects.Body))
	for _, project := range projects.Body.Projects {
		if project.UID == uid {
			return project, true
		}
	}
	return api.ProjectOut{}, false
}

func (p *relayProcess) bridgeStatus(name string) api.FederationBridgeStatusBody {
	status, raw := p.get("/api/v1/federation/bridges/"+name, p.ownerToken)
	require.Equal(p.t, http.StatusOK, status, "%s", raw)
	var bridge api.FederationBridgeStatusBody
	require.NoError(p.t, json.Unmarshal(raw, &bridge))
	return bridge
}
