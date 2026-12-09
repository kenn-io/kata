package daemon_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/jsonl"
)

// TestRelayAdoptionProcesses exercises the public CLI against independent
// daemons. Removing the adopt-existing flag, requiring a hub owner credential,
// or losing original identity/history during baseline must break this contract.
func TestRelayAdoptionProcesses(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs isolated hub and source processes")
	}
	binary := buildRelayProcessCLI(t)
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			hubHome, sourceHome := relayProcessHome(t), relayProcessHome(t)
			bootstrap, account, sourceAccount := relayProcessToken(t), relayProcessToken(t), relayProcessToken(t)
			sourceOwner := relayProcessToken(t)
			var hubStore db.Storage
			var storageConfig string
			hubDSN := filepath.Join(hubHome, "kata.db")
			if backend == "postgres" {
				dsn, cleanup := pgstoretest.NewDatabase(t, t.Context())
				t.Cleanup(cleanup)
				store, err := pgstore.Open(t.Context(), dsn)
				require.NoError(t, err)
				hubStore = store
				hubDSN = dsn
				storageConfig = fmt.Sprintf("[storage]\ndsn = %q\n", dsn)
			} else {
				store, err := sqlitestore.Open(t.Context(), filepath.Join(hubHome, "kata.db"))
				require.NoError(t, err)
				hubStore = store
			}
			// Owner-only scratch provisioning ends before the adopting daemon is
			// started. Its catalog receives only this ordinary unscoped account.
			_, _, err := hubStore.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
				Actor: "publishing-account", AdminActor: "scratch-owner", PlaintextToken: account,
			})
			require.NoError(t, err)
			hubUID := hubStore.InstanceUID()
			require.NoError(t, hubStore.Close())
			writeRelayProcessConfig(t, hubHome, storageConfig+fmt.Sprintf("[auth]\ntoken = %q\nrequire_token_identity = true\n", bootstrap))
			hub := startRelayProcess(t, binary, hubHome)
			hub.openHistory(hubDSN, backend)
			status, raw := hub.get("/api/v1/instance", account)
			require.Equal(t, http.StatusOK, status, "%s", raw)
			var identity struct {
				Auth struct {
					Kind  string `json:"kind"`
					Actor string `json:"actor"`
				} `json:"auth"`
			}
			require.NoError(t, json.Unmarshal(raw, &identity))
			require.Equal(t, "publishing-account", identity.Auth.Actor)
			status, raw = hub.get("/api/v1/tokens", account)
			// Native host policy conceals owner-only operations from ordinary
			// accounts, as in TestCreateTokenEndpoint_DBTokenForbidden.
			require.Equal(t, http.StatusNotFound, status, "the publishing credential cannot see token administration: %s", raw)
			require.Equal(t, "not_found", bridgeErrorCode(t, raw))

			original := seedRelayProcessSource(t, sourceHome, hubUID, sourceAccount)
			writeRelayProcessConfig(t, sourceHome, fmt.Sprintf("[auth]\ntoken = %q\nrequire_token_identity = true\n[[daemon]]\nname = \"selected-hub\"\nurl = %q\ntoken = %q\n", sourceOwner, hub.url, account))
			source := startRelayProcess(t, binary, sourceHome)
			source.ownerToken = sourceOwner
			source.openHistory(filepath.Join(sourceHome, "kata.db"), "sqlite")
			require.True(t, hub.healthy())

			// The source CLI uses only its own local owner token for bridge
			// administration. Its catalog has an ordinary hub account; the hub
			// bootstrap token is never passed to the source, CLI or leaf.
			args := []string{"federation", "bridge", "connect", "--project", original.ProjectName,
				"--hub-daemon", "selected-hub", "--hub-project", original.ProjectName,
				"--adopt-existing", "--serve-downstream", "--as", "local-member", "--json"}
			output, err := source.cli(append(args, "--preflight")...)
			require.NoError(t, err, "ordinary-account adoption preflight: %s", output)
			var preview struct {
				Status          string `json:"status"`
				UpstreamAccount string `json:"upstream_account"`
			}
			require.NoError(t, json.Unmarshal(output, &preview))
			require.Equal(t, "ready", preview.Status)
			require.Equal(t, "publishing-account", preview.UpstreamAccount)
			_, published := hub.projectByUID(original.ProjectUID, account)
			require.False(t, published, "preflight must not publish a hub project")
			sourceProject, found := source.projectByUID(original.ProjectUID, sourceAccount)
			require.True(t, found)
			assertRelayProcessOriginal(t, source, sourceProject, sourceAccount, original)
			require.True(t, hub.healthy(), "publication must not restart or stop the hub")
			output, err = source.cli(args...)
			require.NoError(t, err, "ordinary-account adoption commit: %s", output)
			require.True(t, hub.healthy())
			awaitRelayProcess(t, "source cutover", func() error {
				state := source.bridgeStatus(original.ProjectName)
				if state.State != "connected" || state.SourcePaused {
					return fmt.Errorf("bridge state %s", state.State)
				}
				return source.drained(state.ProjectID, sourceAccount)
			})
			hubProject, found := hub.projectByUID(original.ProjectUID, account)
			require.True(t, found)
			require.Equal(t, original.ProjectName, hubProject.Name)
			sourceState := source.bridgeStatus(original.ProjectName)
			require.Equal(t, original.ProjectUID, sourceState.ProjectUID)
			require.Equal(t, hub.url, sourceState.HubURL)
			require.NotNil(t, sourceState.Relay)
			require.Equal(t, hubUID, sourceState.Relay.UpstreamInstanceUID)
			require.True(t, sourceState.Relay.ServeDownstream)
			assertRelayProcessOriginal(t, hub, hubProject, account, original)
			assertRelayProcessOriginal(t, source, sourceProject, sourceAccount, original)
		})
	}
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

func (p *relayProcess) showIssue(projectID int64, uid, token string) api.ShowIssueResponseBody {
	status, raw := p.get(fmt.Sprintf("/api/v1/projects/%d/issues/%s?include_deleted=true", projectID, uid), token)
	require.Equal(p.t, http.StatusOK, status, "%s", raw)
	var issue api.ShowIssueResponseBody
	require.NoError(p.t, json.Unmarshal(raw, &issue))
	require.False(p.t, issue.CommentsTruncated, "small process fixture must fit one complete comment page")
	return issue
}

// Inspect original rows while the independent daemon serves. The live event
// polling API deliberately resets old cursors when attribution receipts change;
// that invalidation is not an archival-history read or a destructive reset.
// Opening with ReadOnly skips native initialization/migration/write paths.
func (p *relayProcess) openHistory(dsn, backend string) {
	p.t.Helper()
	var store db.Storage
	if backend == "postgres" {
		reader, err := pgstore.Open(p.t.Context(), dsn, db.ReadOnly())
		require.NoError(p.t, err)
		store = reader
	} else {
		reader, err := sqlitestore.Open(p.t.Context(), dsn, db.ReadOnly())
		require.NoError(p.t, err)
		store = reader
	}
	p.history = store
	p.t.Cleanup(func() { require.NoError(p.t, store.Close()) })
}

func (p *relayProcess) events(projectID int64) map[string]api.EventEnvelope {
	p.t.Helper()
	require.NotNil(p.t, p.history)
	snapshotter, ok := p.history.(interface {
		BeginExportSnapshot(context.Context) (db.Storage, func() error, error)
	})
	require.True(p.t, ok)
	snapshot, release, err := snapshotter.BeginExportSnapshot(p.t.Context())
	require.NoError(p.t, err)
	defer func() { require.NoError(p.t, release()) }()
	reader, ok := snapshot.(db.FederationPublicationSnapshotReader)
	require.True(p.t, ok)
	all := map[string]api.EventEnvelope{}
	for row, err := range reader.ExportFederationPublicationEvents(p.t.Context(), projectID) {
		require.NoError(p.t, err)
		_, duplicate := all[row.UID]
		require.False(p.t, duplicate, "duplicate original event UID")
		all[row.UID] = api.EventEnvelope{EventID: row.ID, EventUID: row.UID,
			OriginInstanceUID: row.OriginInstanceUID, ProjectID: row.ProjectID,
			ProjectUID: row.ProjectUID, ProjectName: row.ProjectName,
			IssueID: row.IssueID, IssueUID: row.IssueUID, RelatedIssueID: row.RelatedIssueID,
			RelatedIssueUID: row.RelatedIssueUID, Type: row.Type, Actor: row.Actor,
			HLCPhysicalMS: row.HLCPhysicalMS, HLCCounter: row.HLCCounter,
			ContentHash: row.ContentHash, Payload: row.Payload, CreatedAt: relayProcessTime(p.t, row.CreatedAt)}
		require.LessOrEqual(p.t, len(all), 10000, "process fixture history must remain bounded")
	}
	return all
}

func (p *relayProcess) drained(projectID int64, token string) error {
	status, raw := p.get(fmt.Sprintf("/api/v1/projects/%d/federation/status", projectID), token)
	require.Equal(p.t, http.StatusOK, status, "%s", raw)
	var body api.FederationStatusBody
	require.NoError(p.t, json.Unmarshal(raw, &body))
	require.Len(p.t, body.Statuses, 1)
	state := body.Statuses[0]
	if !state.Enabled || state.PendingPushCount != 0 || state.PendingPushHighWaterEventID != 0 ||
		state.LiveClaimCount != 0 || state.PendingClaimCount != 0 || state.ActiveQuarantineCount != 0 ||
		len(state.ActiveQuarantines) != 0 || state.UnresolvedViolationCount != 0 || state.ResetBlocker != "" ||
		(state.LastError != nil && *state.LastError != "") {
		return fmt.Errorf("project %s has unfinished relay work: pending=%d claims=%d/%d quarantine=%d reset_blocker=%s",
			state.ProjectUID, state.PendingPushCount, state.LiveClaimCount, state.PendingClaimCount, state.ActiveQuarantineCount, state.ResetBlocker)
	}
	return nil
}

func relayProcessTime(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339Nano, value)
	require.NoError(t, err)
	return parsed
}

func assertRelayProcessOriginal(t *testing.T, process *relayProcess, project api.ProjectOut, token string, original db.FederationPublication) {
	t.Helper()
	issues := assertRelayProcessContent(t, process, project, token, original)
	for _, record := range original.Records {
		switch row := record.(type) {
		case *db.ProjectExport:
			require.True(t, relayProcessTime(t, row.CreatedAt).Equal(project.CreatedAt),
				"source and published hub must preserve the original project creation time")
		case *db.IssueLabelExport:
			for _, label := range issues[row.IssueID].Labels {
				if label.Label == row.Label {
					require.Equal(t, row.Author, label.Author)
					require.True(t, relayProcessTime(t, row.CreatedAt).Equal(label.CreatedAt))
				}
			}
		}
	}
}

func assertRelayProcessContent(t *testing.T, process *relayProcess, project api.ProjectOut, token string, original db.FederationPublication) map[int64]api.ShowIssueResponseBody {
	t.Helper()
	require.Equal(t, original.ProjectUID, project.UID)
	issues := map[int64]api.ShowIssueResponseBody{}
	for _, record := range original.Records {
		if row, ok := record.(*db.IssueExport); ok {
			read := process.showIssue(project.ID, row.UID, token)
			issues[row.ID] = read
			require.Equal(t, row.UID, read.Issue.UID)
			require.Equal(t, row.ShortID, read.Issue.ShortID)
			require.Equal(t, project.ID, read.Issue.ProjectID)
			require.Equal(t, row.Author, read.Issue.Author)
			require.Equal(t, row.Title, read.Issue.Title)
			require.Equal(t, row.Body, read.Issue.Body)
			require.Equal(t, row.Status, read.Issue.Status)
			require.True(t, relayProcessTime(t, row.CreatedAt).Equal(read.Issue.CreatedAt))
			require.True(t, relayProcessTime(t, row.UpdatedAt).Equal(read.Issue.UpdatedAt))
			require.JSONEq(t, string(row.Metadata), string(read.Issue.Metadata))
			if row.DeletedAt == nil {
				require.Nil(t, read.Issue.DeletedAt)
			} else {
				require.NotNil(t, read.Issue.DeletedAt)
				require.True(t, relayProcessTime(t, *row.DeletedAt).Equal(*read.Issue.DeletedAt))
			}
		}
	}
	expectedLabels := map[int64][]string{}
	expectedComments := map[int64]int{}
	for _, record := range original.Records {
		switch row := record.(type) {
		case *db.ProjectExport:
			require.JSONEq(t, string(row.Metadata), string(project.Metadata))
		case *db.CommentExport:
			expectedComments[row.IssueID]++
			var found bool
			for _, comment := range issues[row.IssueID].Comments {
				if comment.UID != row.UID {
					continue
				}
				found = true
				require.Equal(t, row.Author, comment.Author)
				require.Equal(t, row.Teammate, comment.Teammate)
				require.Equal(t, row.Body, comment.Body)
				require.Equal(t, row.ReplyToUID, comment.ReplyToUID)
				require.Equal(t, row.ReplyKind, comment.ReplyKind)
				require.True(t, relayProcessTime(t, row.CreatedAt).Equal(comment.CreatedAt))
				if row.EditedAt == "" {
					require.Nil(t, comment.EditedAt)
				} else {
					require.NotNil(t, comment.EditedAt)
					require.True(t, relayProcessTime(t, row.EditedAt).Equal(*comment.EditedAt))
				}
			}
			require.True(t, found, "original comment %s must survive baseline", row.UID)
		case *db.IssueLabelExport:
			expectedLabels[row.IssueID] = append(expectedLabels[row.IssueID], row.Label)
		case *db.LinkExport:
			var found bool
			for _, link := range issues[row.FromIssueID].Links {
				if link.From.UID == row.FromIssueUID && link.To.UID == row.ToIssueUID && link.Type == row.Type {
					found = true
					require.Equal(t, row.Author, link.Author)
					require.True(t, relayProcessTime(t, row.CreatedAt).Equal(link.CreatedAt))
				}
			}
			require.True(t, found, "original intra-project link must survive baseline")
		}
	}
	for id, issue := range issues {
		var labels []string
		for _, label := range issue.Labels {
			labels = append(labels, label.Label)
		}
		require.ElementsMatch(t, expectedLabels[id], labels, "exact label names and issue associations must survive baseline")
		require.Len(t, issue.Comments, expectedComments[id], "original comments must survive without duplication")
	}
	assertRelayProcessHistory(t, original, process.events(project.ID))
	return issues
}

func assertRelayProcessHistory(t *testing.T, original db.FederationPublication, events map[string]api.EventEnvelope) {
	t.Helper()
	var previous int64
	for _, record := range original.Records {
		row, ok := record.(*db.EventExport)
		if !ok {
			continue
		}
		want := api.EventEnvelope{EventUID: row.UID, OriginInstanceUID: row.OriginInstanceUID,
			ProjectUID: original.ProjectUID, ProjectName: row.ProjectName, IssueUID: row.IssueUID,
			RelatedIssueUID: row.RelatedIssueUID, Type: row.Type, Actor: row.Actor,
			HLCPhysicalMS: row.HLCPhysicalMS, HLCCounter: row.HLCCounter, ContentHash: row.ContentHash,
			Payload: row.Payload, CreatedAt: relayProcessTime(t, row.CreatedAt)}
		assertRelayProcessEvent(t, want, events)
		require.Greater(t, events[row.UID].EventID, previous, "original event order must survive native ID remapping")
		previous = events[row.UID].EventID
	}
}

// Relay replicas have independent local catalog names. Publication retains
// these three host-local catalog event families on source and hub, but native
// relay transport carries portable history rather than replaying their catalog.
// All other original rows remain mandatory, including every issue event.
func assertRelayProcessEvent(t *testing.T, expected api.EventEnvelope, events map[string]api.EventEnvelope) {
	t.Helper()
	actual, found := events[expected.EventUID]
	require.True(t, found, "original event %s must remain", expected.EventUID)
	// Numeric row IDs may change. All portable identity, history, payload bytes
	// and hash fields are compared as observed, without recomputing either hash.
	portable := func(event api.EventEnvelope) db.RemoteEvent {
		return db.RemoteEvent{EventUID: event.EventUID, OriginInstanceUID: event.OriginInstanceUID,
			ProjectUID: event.ProjectUID, ProjectName: event.ProjectName, IssueUID: event.IssueUID,
			RelatedIssueUID: event.RelatedIssueUID, Type: event.Type, Actor: event.Actor,
			HLCPhysicalMS: event.HLCPhysicalMS, HLCCounter: event.HLCCounter, ContentHash: event.ContentHash,
			Payload: event.Payload, CreatedAt: event.CreatedAt.UTC()}
	}
	require.Equal(t, portable(expected), portable(actual))
}
