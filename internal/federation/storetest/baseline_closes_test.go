package storetest

import (
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
)

// Contract: a hub baseline includes the current close's message, evidence,
// author, timestamp, and successor for every closed task, so direct spokes keep
// audit closes, close-message search, and show evidence/successors across hub
// purges and late joins without duplicating hub close events or breaking older
// spokes.
func TestDirectSpokeKeepsCloseEvidenceAfterHubPurge(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			hub, spoke := nativeStore(t, backend), nativeStore(t, backend)
			httpHub := nativeHTTP(t, hub)

			project, err := hub.CreateProject(ctx, "hub-project")
			require.NoError(t, err)
			rootBinding, err := hub.EnableProjectFederation(ctx, project.ID, "admin")
			require.NoError(t, err)

			joinDirectSpoke := func(target db.Storage, name string) (db.Project, db.FederationBinding, config.FederationCredential) {
				t.Helper()
				grant, err := hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
					ProjectID:        &project.ID,
					SpokeInstanceUID: target.InstanceUID(),
					Capabilities:     "pull,push",
					Actor:            "member",
				})
				require.NoError(t, err)
				local, err := target.CreateProjectWithUID(ctx, name, project.UID)
				require.NoError(t, err)
				binding, err := target.UpsertFederationBinding(ctx, db.FederationBinding{
					ProjectID:            local.ID,
					Role:                 db.FederationRoleSpoke,
					HubURL:               httpHub.URL,
					HubProjectID:         project.ID,
					HubProjectUID:        project.UID,
					ReplayHorizonEventID: rootBinding.ReplayHorizonEventID,
					Enabled:              true,
					PushEnabled:          true,
					Actor:                "member",
				})
				require.NoError(t, err)
				cred := config.FederationCredential{HubURL: httpHub.URL, HubProjectID: project.ID, Token: grant.Token}
				return local, binding, cred
			}

			replica, binding, cred := joinDirectSpoke(spoke, "spoke-project")

			// Create 4 tasks closed in different ways plus 2 unrelated tasks to purge.
			t1, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Login fails after reset", Author: "alice"})
			require.NoError(t, err)
			t2, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Duplicate login bug", Author: "bob"})
			require.NoError(t, err)
			t3, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Old auth workaround", Author: "carol"})
			require.NoError(t, err)
			t4, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Flaky token refresh", Author: "alice"})
			require.NoError(t, err)
			purge1, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Unrelated purge 1", Author: "admin"})
			require.NoError(t, err)
			purge2, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Unrelated purge 2", Author: "admin"})
			require.NoError(t, err)

			_, c1, _, err := hub.CloseIssue(ctx, t1.ID, "done", "alice", "Cleared stale session cookie", []db.Evidence{
				{Type: "commit", SHA: "abcdef123456"},
				{Type: "test", Command: "go test ./internal/auth"},
			})
			require.NoError(t, err)
			_, c2, _, err := hub.CloseIssue(ctx, t2.ID, "duplicate", "bob", "Same root cause as login reset", []db.Evidence{
				{Type: "duplicate-of", IssueRef: t1.UID},
			})
			require.NoError(t, err)
			_, c3, _, err := hub.CloseIssue(ctx, t3.ID, "wontfix", "carol", "Replaced by new session handler", []db.Evidence{
				{Type: "superseded-by", IssueRef: t1.UID},
			})
			require.NoError(t, err)
			// Close t4 once, reopen it, then close it again so only the current close belongs in the baseline.
			_, oldC4, _, err := hub.CloseIssue(ctx, t4.ID, "done", "bob", "Premature fix before retry", nil)
			require.NoError(t, err)
			_, _, _, err = hub.ReopenIssue(ctx, t4.ID, "alice")
			require.NoError(t, err)
			_, c4, _, err := hub.CloseIssue(ctx, t4.ID, "done", "alice", "Final verified token refresh fix", []db.Evidence{
				{Type: "commit", SHA: "998877665544"},
			})
			require.NoError(t, err)

			// Initial sync brings all tasks and closes to the spoke.
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, binding, cred))

			// Hub purges an unrelated task, forcing the direct spoke to reset and reload.
			_, err = hub.PurgeIssue(ctx, purge1.ID, "admin", new("cleanup"))
			require.NoError(t, err)
			binding, err = spoke.FederationBindingByProject(ctx, replica.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, binding, cred))

			// Trigger a second purge too so we confirm hub close history stays deduplicated
			// and survives repeated baseline refreshes.
			_, err = hub.PurgeIssue(ctx, purge2.ID, "admin", new("cleanup 2"))
			require.NoError(t, err)
			binding, err = spoke.FederationBindingByProject(ctx, replica.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, binding, cred))

			assertSpokeHasAllCloses := func(target db.Storage, localProject db.Project) {
				t.Helper()
				window, err := target.EventsInWindow(ctx, db.EventsInWindowParams{
					ProjectID: localProject.ID,
					Since:     time.Time{}.UTC().Format("2006-01-02T15:04:05.000Z"),
					Until:     time.Now().Add(time.Hour).UTC().Format("2006-01-02T15:04:05.000Z"),
					Types:     []string{"issue.closed"},
				})
				require.NoError(t, err)
				require.Len(t, window, 4, "audit closes must show all 4 current closes")
				byUID := make(map[string]db.Event, len(window))
				for _, ev := range window {
					byUID[ev.UID] = ev
				}
				require.NotContains(t, byUID, oldC4.UID, "superseded pre-reopen close must not be in baseline")

				for _, want := range []struct {
					issueUID, closeUID, author, message, evidenceRef string
					closedAt                                         time.Time
				}{
					{t1.UID, c1.UID, "alice", "Cleared stale session cookie", "abcdef123456", c1.CreatedAt},
					{t2.UID, c2.UID, "bob", "Same root cause as login reset", t1.UID, c2.CreatedAt},
					{t3.UID, c3.UID, "carol", "Replaced by new session handler", t1.UID, c3.CreatedAt},
					{t4.UID, c4.UID, "alice", "Final verified token refresh fix", "998877665544", c4.CreatedAt},
				} {
					gotEvent, ok := byUID[want.closeUID]
					require.True(t, ok, "missing close event %s for issue %s", want.closeUID, want.issueUID)
					require.Equal(t, want.author, gotEvent.Actor)
					require.Equal(t, want.closedAt.UTC().Truncate(time.Millisecond), gotEvent.CreatedAt.UTC().Truncate(time.Millisecond))

					issue, err := target.IssueByUID(ctx, want.issueUID, db.IncludeDeletedNo)
					require.NoError(t, err)
					effective, err := httpd.EffectiveIssueCloseEvent(ctx, target, issue)
					require.NoError(t, err)
					require.NotNil(t, effective, "kata show effective close must be present for %s", want.issueUID)
					require.Equal(t, want.closeUID, effective.UID)
					require.Equal(t, want.author, effective.Actor)
					require.Contains(t, effective.Payload, want.message)
					require.Contains(t, effective.Payload, want.evidenceRef)
				}

				// Search by close message finds the closed task.
				hits, err := target.SearchFTS(ctx, db.SearchFTSParams{
					ProjectID: localProject.ID,
					Query:     "cookie",
					Status:    "",
					Limit:     10,
				})
				require.NoError(t, err)
				require.Len(t, hits, 1)
				require.Equal(t, t1.UID, hits[0].Issue.UID)

				// EffectiveCloseMessages returns all 4 current close messages.
				msgs, err := target.EffectiveCloseMessages(ctx, localProject.ID, []string{t1.UID, t2.UID, t3.UID, t4.UID})
				require.NoError(t, err)
				require.Equal(t, "Cleared stale session cookie", msgs[t1.UID])
				require.Equal(t, "Final verified token refresh fix", msgs[t4.UID])
			}

			// Original spoke keeps all 4 closes after both hub purges.
			assertSpokeHasAllCloses(spoke, replica)

			// Hub itself still has only its original 5 issue.closed events (no duplicates from baselines).
			hubCloses, err := hub.EventsInWindow(ctx, db.EventsInWindowParams{
				ProjectID: project.ID,
				Since:     time.Time{}.UTC().Format("2006-01-02T15:04:05.000Z"),
				Until:     time.Now().Add(time.Hour).UTC().Format("2006-01-02T15:04:05.000Z"),
				Types:     []string{"issue.closed"},
			})
			require.NoError(t, err)
			require.Len(t, hubCloses, 5, "hub audit closes must not duplicate baseline close history")

			// A new direct spoke joining after the purges gets all 4 closes from the start.
			lateSpoke := nativeStore(t, backend)
			lateReplica, lateBinding, lateCred := joinDirectSpoke(lateSpoke, "late-spoke-project")
			require.NoError(t, federation.SyncFederationOnce(ctx, lateSpoke, lateBinding, lateCred))
			assertSpokeHasAllCloses(lateSpoke, lateReplica)

			// An older spoke that lacks baseline_closes_v1 (even if it advertises
			// adoption_closes_v1) still syncs cleanly without receiving raw
			// issue.close_history events.
			olderFeatures := strings.ReplaceAll(db.SupportedEventFeatures, ","+db.BaselineClosesEventFeature, "")
			grant, err := hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
				ProjectID:        &project.ID,
				SpokeInstanceUID: lateSpoke.InstanceUID(),
				Capabilities:     "pull",
				Actor:            "legacy-spoke",
			})
			require.NoError(t, err)
			currentHubBinding, err := hub.FederationBindingByProject(ctx, project.ID)
			require.NoError(t, err)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, httpHub.URL+"/api/v1/projects/"+strings.TrimSpace(jsonNumber(project.ID))+"/federation/events?after_id="+strings.TrimSpace(jsonNumber(currentHubBinding.ReplayHorizonEventID-1))+"&limit=100", nil)
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer "+grant.Token)
			req.Header.Set(db.EventFeaturesHeader, olderFeatures)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			var page struct {
				Events []struct {
					Type string `json:"type"`
				} `json:"events"`
			}
			require.NoError(t, json.UnmarshalRead(resp.Body, &page))
			require.NotEmpty(t, page.Events)
			for _, ev := range page.Events {
				require.NotEqual(t, "issue.close_history", ev.Type, "older spokes without baseline_closes_v1 must not receive issue.close_history")
			}
		})
	}
}

func jsonNumber(id int64) string {
	raw, _ := json.Marshal(id)
	return string(raw)
}
