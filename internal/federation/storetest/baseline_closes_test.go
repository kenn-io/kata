package storetest

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/uid"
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
			_, c3, _, err := hub.CloseIssue(ctx, t3.ID, "superseded", "carol", "Replaced by new session handler", []db.Evidence{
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

				// HTTP show resolves the real successor for both duplicate and superseded tasks.
				spokeHTTP := nativeHTTP(t, target)
				for _, uidRef := range []string{t2.UID, t3.UID} {
					issue, err := target.IssueByUID(ctx, uidRef, db.IncludeDeletedNo)
					require.NoError(t, err)
					showReq, err := http.NewRequestWithContext(ctx, http.MethodGet,
						spokeHTTP.URL+"/api/v1/projects/"+strings.TrimSpace(jsonNumber(localProject.ID))+"/issues/"+issue.ShortID, nil)
					require.NoError(t, err)
					showResp, err := http.DefaultClient.Do(showReq)
					require.NoError(t, err)
					var shown struct {
						Issue struct {
							Successor *api.IssueRef `json:"successor"`
						} `json:"issue"`
					}
					require.NoError(t, json.UnmarshalRead(showResp.Body, &shown))
					_ = showResp.Body.Close()
					require.Equal(t, http.StatusOK, showResp.StatusCode)
					require.NotNil(t, shown.Issue.Successor, "show must resolve successor for %s", uidRef)
					require.Equal(t, t1.UID, shown.Issue.Successor.UID)
				}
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

// Contract: a spoke-origin close survives a hub purge and a subsequent cross-project
// move without remote-event conflicts or phantom pending local writes, and a
// hub-origin close backfilled by a move after a purge does not refire pull hooks.
func TestDirectSpokeMoveAfterPurgeReconcilesBaselineCloses(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			hub, spoke := nativeStore(t, backend), nativeStore(t, backend)
			httpHub := nativeHTTP(t, hub)

			srcHub, err := hub.CreateProject(ctx, "source-hub")
			require.NoError(t, err)
			srcHubBinding, err := hub.EnableProjectFederation(ctx, srcHub.ID, "admin")
			require.NoError(t, err)
			dstHub, err := hub.CreateProject(ctx, "dest-hub")
			require.NoError(t, err)
			dstHubBinding, err := hub.EnableProjectFederation(ctx, dstHub.ID, "admin")
			require.NoError(t, err)

			join := func(hubProj db.Project, hubBinding db.FederationBinding, localName string) (db.Project, db.FederationBinding, config.FederationCredential) {
				t.Helper()
				grant, err := hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
					ProjectID:        &hubProj.ID,
					SpokeInstanceUID: spoke.InstanceUID(),
					Capabilities:     "pull,push",
					Actor:            "member",
				})
				require.NoError(t, err)
				local, err := spoke.CreateProjectWithUID(ctx, localName, hubProj.UID)
				require.NoError(t, err)
				binding, err := spoke.UpsertFederationBinding(ctx, db.FederationBinding{
					ProjectID:            local.ID,
					Role:                 db.FederationRoleSpoke,
					HubURL:               httpHub.URL,
					HubProjectID:         hubProj.ID,
					HubProjectUID:        hubProj.UID,
					ReplayHorizonEventID: hubBinding.ReplayHorizonEventID,
					Enabled:              true,
					PushEnabled:          true,
					Actor:                "member",
				})
				require.NoError(t, err)
				cred := config.FederationCredential{HubURL: httpHub.URL, HubProjectID: hubProj.ID, Token: grant.Token}
				return local, binding, cred
			}

			srcLocal, _, srcCred := join(srcHub, srcHubBinding, "source-spoke")
			dstLocal, _, dstCred := join(dstHub, dstHubBinding, "dest-spoke")

			// Create one spoke-closed task, one hub-closed task, and two unrelated tasks to purge.
			spokeTask, _, err := spoke.CreateIssue(ctx, db.CreateIssueParams{ProjectID: srcLocal.ID, Title: "Spoke closed", Author: "member"})
			require.NoError(t, err)
			_, spokeClose, _, err := spoke.CloseIssue(ctx, spokeTask.ID, "done", "member", "Closed on spoke", []db.Evidence{{Type: "commit", SHA: "111111111111"}})
			require.NoError(t, err)

			hubTask, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: srcHub.ID, Title: "Hub closed", Author: "admin"})
			require.NoError(t, err)
			_, hubClose, _, err := hub.CloseIssue(ctx, hubTask.ID, "done", "admin", "Closed on hub", []db.Evidence{{Type: "commit", SHA: "222222222222"}})
			require.NoError(t, err)

			purge1, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: srcHub.ID, Title: "Purge 1", Author: "admin"})
			require.NoError(t, err)
			purge2, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: srcHub.ID, Title: "Purge 2", Author: "admin"})
			require.NoError(t, err)

			var deliveredHubCloses, deliveredSpokeCloses int
			onPulled := func(_ int64, events []db.Event) {
				for _, ev := range events {
					switch ev.UID {
					case hubClose.UID:
						deliveredHubCloses++
					case spokeClose.UID:
						deliveredSpokeCloses++
					}
				}
			}

			syncBoth := func() {
				t.Helper()
				bSrc, err := spoke.FederationBindingByProject(ctx, srcLocal.ID)
				require.NoError(t, err)
				require.NoError(t, federation.SyncFederationOnceWithPulledEvents(ctx, spoke, bSrc, srcCred, client.Opts{}, onPulled))
				bDst, err := spoke.FederationBindingByProject(ctx, dstLocal.ID)
				require.NoError(t, err)
				require.NoError(t, federation.SyncFederationOnceWithPulledEvents(ctx, spoke, bDst, dstCred, client.Opts{}, onPulled))
			}

			// Initial sync pushes spokeTask/spokeClose and pulls hubTask/hubClose (hook fires once).
			syncBoth()
			require.Equal(t, 1, deliveredHubCloses)

			// Unrelated purge forces source spoke to reset and restore baseline closes.
			_, err = hub.PurgeIssue(ctx, purge1.ID, "admin", new("cleanup"))
			require.NoError(t, err)
			syncBoth()
			require.Equal(t, 1, deliveredHubCloses, "baseline close restoration must not refire hooks")

			// Historical spoke-origin close must not count as pending local push.
			srcBinding, err := spoke.FederationBindingByProject(ctx, srcLocal.ID)
			require.NoError(t, err)
			pendingCount, _, err := spoke.PendingFederationPushStats(ctx, srcLocal.ID, spoke.InstanceUID(), srcBinding.PushCursorEventID)
			require.NoError(t, err)
			require.Zero(t, pendingCount, "baseline historical close with local origin must not be a pending push")

			// Hub moves both closed tasks into dest-hub, backfilling their live issue.closed events.
			hubSpokeTask, err := hub.IssueByUID(ctx, spokeTask.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = hub.MoveIssueProject(ctx, db.MoveIssueProjectIn{
				IssueID: hubSpokeTask.ID, FromProjectID: srcHub.ID, ToProjectID: dstHub.ID,
				IfMatchRev: hubSpokeTask.Revision, Actor: "admin",
			})
			require.NoError(t, err)
			hubClosedTask, err := hub.IssueByUID(ctx, hubTask.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = hub.MoveIssueProject(ctx, db.MoveIssueProjectIn{
				IssueID: hubClosedTask.ID, FromProjectID: srcHub.ID, ToProjectID: dstHub.ID,
				IfMatchRev: hubClosedTask.Revision, Actor: "admin",
			})
			require.NoError(t, err)

			// Syncing both projects must succeed without remote event uid conflict,
			// without refiring hooks for hubClose or spokeClose, and without creating pending local writes.
			syncBoth()
			require.Equal(t, 1, deliveredHubCloses, "move backfill replacing a historical close must not refire hooks")
			require.Zero(t, deliveredSpokeCloses, "move backfill upgrading an acknowledged spoke-origin close must not refire hooks")

			for _, localProj := range []db.Project{srcLocal, dstLocal} {
				b, err := spoke.FederationBindingByProject(ctx, localProj.ID)
				require.NoError(t, err)
				pending, _, err := spoke.PendingFederationPushStats(ctx, localProj.ID, spoke.InstanceUID(), b.PushCursorEventID)
				require.NoError(t, err)
				require.Zero(t, pending, "reconciled live close must not create pending local pushes in %s", localProj.Name)
			}

			// A second purge in source-hub still resets cleanly (not blocked by pending push).
			_, err = hub.PurgeIssue(ctx, purge2.ID, "admin", new("cleanup 2"))
			require.NoError(t, err)
			syncBoth()

			// Both moved tasks keep their effective closes on the spoke.
			for _, want := range []struct{ issueUID, closeUID string }{
				{spokeTask.UID, spokeClose.UID},
				{hubTask.UID, hubClose.UID},
			} {
				got, err := spoke.IssueByUID(ctx, want.issueUID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.Equal(t, dstLocal.ID, got.ProjectID)
				effective, err := httpd.EffectiveIssueCloseEvent(ctx, spoke, got)
				require.NoError(t, err)
				require.NotNil(t, effective)
				require.Equal(t, want.closeUID, effective.UID)
			}
		})
	}
}

// Contract: a same-status issue.updated that shifts closed_at after an explicit
// close still preserves the effective close across a hub purge baseline, and a
// later reopen + non-explicit close clears it.
func TestDirectSpokeBaselineKeepsEffectiveCloseAfterClosedAtShift(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			hub, spoke := nativeStore(t, backend), nativeStore(t, backend)
			httpHub := nativeHTTP(t, hub)

			project, err := hub.CreateProject(ctx, "shifted-hub")
			require.NoError(t, err)
			hubBinding, err := hub.EnableProjectFederation(ctx, project.ID, "admin")
			require.NoError(t, err)

			grant, err := hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
				ProjectID:        &project.ID,
				SpokeInstanceUID: spoke.InstanceUID(),
				Capabilities:     "pull,push",
				Actor:            "member",
			})
			require.NoError(t, err)
			replica, err := spoke.CreateProjectWithUID(ctx, "shifted-spoke", project.UID)
			require.NoError(t, err)
			binding, err := spoke.UpsertFederationBinding(ctx, db.FederationBinding{
				ProjectID:            replica.ID,
				Role:                 db.FederationRoleSpoke,
				HubURL:               httpHub.URL,
				HubProjectID:         project.ID,
				HubProjectUID:        project.UID,
				ReplayHorizonEventID: hubBinding.ReplayHorizonEventID,
				Enabled:              true,
				PushEnabled:          true,
				Actor:                "member",
			})
			require.NoError(t, err)
			cred := config.FederationCredential{HubURL: httpHub.URL, HubProjectID: project.ID, Token: grant.Token}

			task, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Shifted close", Author: "alice"})
			require.NoError(t, err)
			_, closeEv, _, err := hub.CloseIssue(ctx, task.ID, "done", "alice", "Verified shift fix", []db.Evidence{{Type: "commit", SHA: "deadbeef1234"}})
			require.NoError(t, err)

			// Ingest a same-status issue.updated that shifts closed_at by +1 second.
			shiftedAt := closeEv.CreatedAt.Add(time.Second).UTC().Format(db.EventTimestampFormat)
			evUID, err := uid.New()
			require.NoError(t, err)
			originUID, err := uid.New()
			require.NoError(t, err)
			updatePayload := jsontext.Value(`{"status":"closed","closed_at":"` + shiftedAt + `"}`)
			remote := db.RemoteEvent{
				EventUID:          evUID,
				OriginInstanceUID: originUID,
				ProjectUID:        project.UID,
				ProjectName:       project.Name,
				IssueUID:          &task.UID,
				Type:              "issue.updated",
				Actor:             "sync",
				Payload:           updatePayload,
				HLCPhysicalMS:     closeEv.HLCPhysicalMS + 1000,
				HLCCounter:        0,
				CreatedAt:         closeEv.CreatedAt.Add(time.Second),
			}
			remote.ContentHash, err = db.RemoteEventContentHash(remote)
			require.NoError(t, err)
			_, err = hub.InsertRemoteEvent(ctx, project.ID, remote)
			require.NoError(t, err)
			require.NoError(t, hub.MaterializeFederatedProject(ctx, project.ID))

			purgeMe, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Purge trigger", Author: "admin"})
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, binding, cred))

			_, err = hub.PurgeIssue(ctx, purgeMe.ID, "admin", new("cleanup"))
			require.NoError(t, err)
			binding, err = spoke.FederationBindingByProject(ctx, replica.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, binding, cred))

			got, err := spoke.IssueByUID(ctx, task.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			effective, err := httpd.EffectiveIssueCloseEvent(ctx, spoke, got)
			require.NoError(t, err)
			require.NotNil(t, effective, "baseline effective close must survive a same-status closed_at shift")
			require.Equal(t, closeEv.UID, effective.UID)
			require.Contains(t, effective.Payload, "Verified shift fix")
			require.Contains(t, effective.Payload, "deadbeef1234")

			// Reopening and then closing via a non-explicit issue.updated using the
			// ORIGINAL close payload timestamp must still NOT resurrect the baseline close.
			hubTask, err := hub.IssueByUID(ctx, task.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, reopenEv, _, err := hub.ReopenIssue(ctx, hubTask.ID, "alice")
			require.NoError(t, err)
			evUID2, err := uid.New()
			require.NoError(t, err)
			var closePayload struct {
				ClosedAt string `json:"closed_at"`
			}
			require.NoError(t, json.Unmarshal([]byte(closeEv.Payload), &closePayload))
			require.NotEmpty(t, closePayload.ClosedAt)
			remote2 := db.RemoteEvent{
				EventUID:          evUID2,
				OriginInstanceUID: originUID,
				ProjectUID:        project.UID,
				ProjectName:       project.Name,
				IssueUID:          &task.UID,
				Type:              "issue.updated",
				Actor:             "sync",
				Payload:           jsontext.Value(`{"status":"closed","closed_at":"` + closePayload.ClosedAt + `"}`),
				HLCPhysicalMS:     reopenEv.HLCPhysicalMS + 1000,
				HLCCounter:        0,
				CreatedAt:         reopenEv.CreatedAt.Add(time.Second),
			}
			remote2.ContentHash, err = db.RemoteEventContentHash(remote2)
			require.NoError(t, err)
			_, err = hub.InsertRemoteEvent(ctx, project.ID, remote2)
			require.NoError(t, err)
			require.NoError(t, hub.MaterializeFederatedProject(ctx, project.ID))

			binding, err = spoke.FederationBindingByProject(ctx, replica.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, binding, cred))

			got, err = spoke.IssueByUID(ctx, task.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, "closed", got.Status)
			effective, err = httpd.EffectiveIssueCloseEvent(ctx, spoke, got)
			require.NoError(t, err)
			require.Nil(t, effective, "non-explicit close after reopen must not resurrect the baseline close")

			// Repeating an unrelated purge on the hub must still preserve the
			// explicit absence of close attribution on both hub and spoke.
			purgeAgain, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Second unrelated purge", Author: "admin"})
			require.NoError(t, err)
			_, err = hub.PurgeIssue(ctx, purgeAgain.ID, "admin", new("cleanup 2"))
			require.NoError(t, err)
			binding, err = spoke.FederationBindingByProject(ctx, replica.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, binding, cred))

			for label, st := range map[string]db.Storage{"hub": hub, "spoke": spoke} {
				gotAgain, err := st.IssueByUID(ctx, task.UID, db.IncludeDeletedNo)
				require.NoError(t, err, label)
				require.Equal(t, "closed", gotAgain.Status, label)
				effectiveAgain, err := httpd.EffectiveIssueCloseEvent(ctx, st, gotAgain)
				require.NoError(t, err, label)
				require.Nil(t, effectiveAgain, "%s must not resurrect obsolete close evidence after repeated purge", label)
			}
		})
	}
}

func TestDirectSpokePurgeThenRejoinAdoptionKeepsNewerClose(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			hub, spoke, peer := nativeStore(t, backend), nativeStore(t, backend), nativeStore(t, backend)
			httpHub := nativeHTTP(t, hub)

			project, err := hub.CreateProject(ctx, "example-project")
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
				return local, binding, config.FederationCredential{HubURL: httpHub.URL, HubProjectID: project.ID, Token: grant.Token}
			}

			task, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID,
				Title:     "Rejoined closed task",
				Author:    "alice",
			})
			require.NoError(t, err)
			_, _, _, err = hub.CloseIssue(ctx, task.ID, "done", "alice", "Older close evidence", []db.Evidence{
				{Type: "commit", SHA: "111111111111"},
			})
			require.NoError(t, err)

			purgeFirst, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID,
				Title:     "First purge trigger",
				Author:    "admin",
			})
			require.NoError(t, err)
			_, err = hub.PurgeIssue(ctx, purgeFirst.ID, "admin", new("first cleanup"))
			require.NoError(t, err)

			rootBinding, err = hub.FederationBindingByProject(ctx, project.ID)
			require.NoError(t, err)

			spokeReplica, spokeBinding, spokeCred := joinDirectSpoke(spoke, "spoke-replica")
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, spokeBinding, spokeCred))

			peerReplica, peerBinding, peerCred := joinDirectSpoke(peer, "peer-replica")
			require.NoError(t, federation.SyncFederationOnce(ctx, peer, peerBinding, peerCred))

			// Spoke leaves, reopens, recloses with newer evidence, and rejoins through adoption.
			_, err = spoke.LeaveFederationReplica(ctx, spokeReplica.ID)
			require.NoError(t, err)

			spokeTask, err := spoke.IssueByUID(ctx, task.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, _, _, err = spoke.ReopenIssue(ctx, spokeTask.ID, "alice")
			require.NoError(t, err)
			_, newerClose, _, err := spoke.CloseIssue(ctx, spokeTask.ID, "done", "alice", "Newer close evidence", []db.Evidence{
				{Type: "commit", SHA: "222222222222"},
			})
			require.NoError(t, err)

			grant2, err := hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
				ProjectID:                    &project.ID,
				SpokeInstanceUID:             spoke.InstanceUID(),
				Actor:                        "member",
				Capabilities:                 "pull,push",
				AllowAdoptionSnapshotAuthors: true,
			})
			require.NoError(t, err)
			rejoinCred := config.FederationCredential{
				HubURL:       httpHub.URL,
				HubProjectID: project.ID,
				Token:        grant2.Token,
			}
			fedClient, err := federation.NewClient(ctx, httpHub.URL, grant2.Token, client.Opts{})
			require.NoError(t, err)
			hubMeta, err := fedClient.ProjectFederation(ctx, project.ID)
			require.NoError(t, err)
			adopted, err := spoke.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
				ProjectID:            spokeReplica.ID,
				HubURL:               httpHub.URL,
				HubProjectID:         project.ID,
				HubProjectUID:        project.UID,
				HubEventFeatures:     db.SupportedEventFeatures,
				ReplayHorizonEventID: hubMeta.ReplayHorizonEventID,
				Actor:                "member",
			})
			require.NoError(t, err)
			rejoinBinding := adopted.Binding
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, rejoinBinding, rejoinCred))
			rejoinBinding, err = spoke.FederationBindingByProject(ctx, spokeReplica.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, rejoinBinding, rejoinCred))

			peerBinding, err = peer.FederationBindingByProject(ctx, peerReplica.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, peer, peerBinding, peerCred))

			// Hub, rejoining spoke, and teammate peer must all report the newer close evidence.
			for label, st := range map[string]db.Storage{"hub": hub, "spoke": spoke, "peer": peer} {
				got, err := st.IssueByUID(ctx, task.UID, db.IncludeDeletedNo)
				require.NoError(t, err, label)
				require.Equal(t, "closed", got.Status, label)
				effective, err := httpd.EffectiveIssueCloseEvent(ctx, st, got)
				require.NoError(t, err, label)
				require.NotNil(t, effective, label)
				require.Equal(t, newerClose.UID, effective.UID, label)
				require.Contains(t, effective.Payload, "Newer close evidence", label)
				require.Contains(t, effective.Payload, "222222222222", label)
			}

			// A subsequent purge must carry the newer evidence into the fresh baseline
			// and keep it on the hub, existing spokes, and a third purge's fresh spoke.
			purgeSecond, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID,
				Title:     "Second purge trigger",
				Author:    "admin",
			})
			require.NoError(t, err)
			_, err = hub.PurgeIssue(ctx, purgeSecond.ID, "admin", new("second cleanup"))
			require.NoError(t, err)
			rootBinding, err = hub.FederationBindingByProject(ctx, project.ID)
			require.NoError(t, err)

			// Hub itself must still show the newer close after the second purge.
			hubGot, err := hub.IssueByUID(ctx, task.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			hubEffective, err := httpd.EffectiveIssueCloseEvent(ctx, hub, hubGot)
			require.NoError(t, err)
			require.NotNil(t, hubEffective)
			require.Equal(t, newerClose.UID, hubEffective.UID)
			require.Contains(t, hubEffective.Payload, "Newer close evidence")

			late := nativeStore(t, backend)
			_, lateBinding, lateCred := joinDirectSpoke(late, "late-replica")
			require.NoError(t, federation.SyncFederationOnce(ctx, late, lateBinding, lateCred))

			lateGot, err := late.IssueByUID(ctx, task.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			lateEffective, err := httpd.EffectiveIssueCloseEvent(ctx, late, lateGot)
			require.NoError(t, err)
			require.NotNil(t, lateEffective)
			require.Equal(t, newerClose.UID, lateEffective.UID)
			require.Contains(t, lateEffective.Payload, "Newer close evidence")
			require.Contains(t, lateEffective.Payload, "222222222222")

			// A third purge must still propagate the newer close (not the original live close).
			purgeThird, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID,
				Title:     "Third purge trigger",
				Author:    "admin",
			})
			require.NoError(t, err)
			_, err = hub.PurgeIssue(ctx, purgeThird.ID, "admin", new("third cleanup"))
			require.NoError(t, err)
			rootBinding, err = hub.FederationBindingByProject(ctx, project.ID)
			require.NoError(t, err)

			third := nativeStore(t, backend)
			_, thirdBinding, thirdCred := joinDirectSpoke(third, "third-replica")
			require.NoError(t, federation.SyncFederationOnce(ctx, third, thirdBinding, thirdCred))
			thirdGot, err := third.IssueByUID(ctx, task.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			thirdEffective, err := httpd.EffectiveIssueCloseEvent(ctx, third, thirdGot)
			require.NoError(t, err)
			require.NotNil(t, thirdEffective)
			require.Equal(t, newerClose.UID, thirdEffective.UID)
			require.Contains(t, thirdEffective.Payload, "Newer close evidence")
		})
	}
}

func TestDirectSpokeTitleOnlyRejoinPreservesShiftedBaselineClose(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			hub, spoke, peer := nativeStore(t, backend), nativeStore(t, backend), nativeStore(t, backend)
			httpHub := nativeHTTP(t, hub)

			project, err := hub.CreateProject(ctx, "example-project")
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
				return local, binding, config.FederationCredential{HubURL: httpHub.URL, HubProjectID: project.ID, Token: grant.Token}
			}

			task, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID,
				Title:     "Shifted closed task",
				Author:    "alice",
			})
			require.NoError(t, err)
			_, closeEv, _, err := hub.CloseIssue(ctx, task.ID, "done", "alice", "Shifted close evidence", []db.Evidence{
				{Type: "commit", SHA: "333333333333"},
			})
			require.NoError(t, err)

			// Shift closed_at by -1s via a same-status issue.updated before purging
			// (keeping updated_at <= now so a subsequent local title edit wins adoption).
			evUID, err := uid.New()
			require.NoError(t, err)
			originUID, err := uid.New()
			require.NoError(t, err)
			shiftedAt := closeEv.CreatedAt.Add(-time.Second).UTC().Format(db.EventTimestampFormat)
			remote := db.RemoteEvent{
				EventUID:          evUID,
				OriginInstanceUID: originUID,
				ProjectUID:        project.UID,
				ProjectName:       project.Name,
				IssueUID:          &task.UID,
				Type:              "issue.updated",
				Actor:             "sync",
				Payload:           jsontext.Value(`{"status":"closed","closed_at":"` + shiftedAt + `"}`),
				HLCPhysicalMS:     closeEv.HLCPhysicalMS,
				HLCCounter:        closeEv.HLCCounter + 1,
				CreatedAt:         closeEv.CreatedAt,
			}
			remote.ContentHash, err = db.RemoteEventContentHash(remote)
			require.NoError(t, err)
			_, err = hub.InsertRemoteEvent(ctx, project.ID, remote)
			require.NoError(t, err)
			require.NoError(t, hub.MaterializeFederatedProject(ctx, project.ID))

			purgeMe, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID,
				Title:     "Purge trigger",
				Author:    "admin",
			})
			require.NoError(t, err)
			_, err = hub.PurgeIssue(ctx, purgeMe.ID, "admin", new("cleanup"))
			require.NoError(t, err)
			rootBinding, err = hub.FederationBindingByProject(ctx, project.ID)
			require.NoError(t, err)

			spokeReplica, spokeBinding, spokeCred := joinDirectSpoke(spoke, "spoke-replica")
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, spokeBinding, spokeCred))
			peerReplica, peerBinding, peerCred := joinDirectSpoke(peer, "peer-replica")
			require.NoError(t, federation.SyncFederationOnce(ctx, peer, peerBinding, peerCred))

			// Spoke leaves, edits ONLY the title while closed, and rejoins through adoption.
			_, err = spoke.LeaveFederationReplica(ctx, spokeReplica.ID)
			require.NoError(t, err)
			spokeTask, err := spoke.IssueByUID(ctx, task.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			newTitle := "Shifted closed task (renamed)"
			_, _, changed, err := spoke.EditIssue(ctx, db.EditIssueParams{
				IssueID: spokeTask.ID,
				Title:   &newTitle,
				Actor:   "alice",
			})
			require.NoError(t, err)
			require.True(t, changed)

			grant2, err := hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
				ProjectID:                    &project.ID,
				SpokeInstanceUID:             spoke.InstanceUID(),
				Actor:                        "member",
				Capabilities:                 "pull,push",
				AllowAdoptionSnapshotAuthors: true,
			})
			require.NoError(t, err)
			fedClient, err := federation.NewClient(ctx, httpHub.URL, grant2.Token, client.Opts{})
			require.NoError(t, err)
			hubMeta, err := fedClient.ProjectFederation(ctx, project.ID)
			require.NoError(t, err)
			adopted, err := spoke.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
				ProjectID:            spokeReplica.ID,
				HubURL:               httpHub.URL,
				HubProjectID:         project.ID,
				HubProjectUID:        project.UID,
				HubEventFeatures:     db.SupportedEventFeatures,
				ReplayHorizonEventID: hubMeta.ReplayHorizonEventID,
				Actor:                "member",
			})
			require.NoError(t, err)
			rejoinCred := config.FederationCredential{HubURL: httpHub.URL, HubProjectID: project.ID, Token: grant2.Token}
			rejoinBinding := adopted.Binding
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, rejoinBinding, rejoinCred))
			rejoinBinding, err = spoke.FederationBindingByProject(ctx, spokeReplica.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, spoke, rejoinBinding, rejoinCred))

			peerBinding, err = peer.FederationBindingByProject(ctx, peerReplica.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, peer, peerBinding, peerCred))

			for label, st := range map[string]db.Storage{"hub": hub, "spoke": spoke, "peer": peer} {
				got, err := st.IssueByUID(ctx, task.UID, db.IncludeDeletedNo)
				require.NoError(t, err, label)
				require.Equal(t, newTitle, got.Title, label)
				require.Equal(t, "closed", got.Status, label)
				effective, err := httpd.EffectiveIssueCloseEvent(ctx, st, got)
				require.NoError(t, err, label)
				require.NotNil(t, effective, label)
				require.Equal(t, closeEv.UID, effective.UID, label)
				require.Contains(t, effective.Payload, "Shifted close evidence", label)
			}
		})
	}
}

// An adopted closed issue moved to another project keeps its effective close
// evidence on the hub after an unrelated purge refreshes the destination
// baseline, both directly after adoption and when an earlier source baseline
// pinned its close UID before a same-status update shifted closed_at.
func TestAdoptedClosedIssueMovedThenDestinationPurgedKeepsHubCloseEvidence(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, withShiftedSourceBaseline := range []bool{false, true} {
			name := backend + "/ordinary_move"
			if withShiftedSourceBaseline {
				name = backend + "/source_baseline_shifted_closed_at"
			}
			t.Run(name, func(t *testing.T) {
				ctx := t.Context()
				hub, spoke := nativeStore(t, backend), nativeStore(t, backend)
				httpHub := nativeHTTP(t, hub)

				srcHub, err := hub.CreateProject(ctx, "adopted-src")
				require.NoError(t, err)
				_, err = hub.EnableProjectFederation(ctx, srcHub.ID, "admin")
				require.NoError(t, err)
				dstHub, err := hub.CreateProject(ctx, "adopted-dst")
				require.NoError(t, err)
				_, err = hub.EnableProjectFederation(ctx, dstHub.ID, "admin")
				require.NoError(t, err)

				// Create and close a task locally on spoke, then adopt into srcHub.
				localSrc, err := spoke.CreateProject(ctx, "adopted-src-local")
				require.NoError(t, err)
				localTask, _, err := spoke.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: localSrc.ID,
					Title:     "Adopted closed task",
					Author:    "alice",
				})
				require.NoError(t, err)
				_, closeEv, _, err := spoke.CloseIssue(ctx, localTask.ID, "done", "alice", "Adopted evidence", []db.Evidence{
					{Type: "commit", SHA: "abcdef123456"},
				})
				require.NoError(t, err)

				grant, err := hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
					ProjectID:                    &srcHub.ID,
					SpokeInstanceUID:             spoke.InstanceUID(),
					Actor:                        "member",
					Capabilities:                 "pull,push",
					AllowAdoptionSnapshotAuthors: true,
				})
				require.NoError(t, err)
				cred := config.FederationCredential{HubURL: httpHub.URL, HubProjectID: srcHub.ID, Token: grant.Token}
				fedClient, err := federation.NewClient(ctx, httpHub.URL, grant.Token, client.Opts{})
				require.NoError(t, err)
				hubMeta, err := fedClient.ProjectFederation(ctx, srcHub.ID)
				require.NoError(t, err)
				adopted, err := spoke.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
					ProjectID:            localSrc.ID,
					HubURL:               httpHub.URL,
					HubProjectID:         srcHub.ID,
					HubProjectUID:        srcHub.UID,
					HubEventFeatures:     db.SupportedEventFeatures,
					ReplayHorizonEventID: hubMeta.ReplayHorizonEventID,
					Actor:                "member",
				})
				require.NoError(t, err)
				require.NoError(t, federation.SyncFederationOnce(ctx, spoke, adopted.Binding, cred))

				if withShiftedSourceBaseline {
					// Purge an unrelated source issue and refresh the source baseline so
					// the hub writes a source issue.snapshot pinning closeEv.UID.
					srcPurge, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{
						ProjectID: srcHub.ID,
						Title:     "Source purge trigger",
						Author:    "admin",
					})
					require.NoError(t, err)
					_, err = hub.PurgeIssue(ctx, srcPurge.ID, "admin", new("source cleanup"))
					require.NoError(t, err)
					_, err = fedClient.ProjectFederation(ctx, srcHub.ID)
					require.NoError(t, err)
				}

				// Move the adopted closed issue on the hub into dstHub.
				hubTask, err := hub.IssueByUID(ctx, localTask.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				_, err = hub.MoveIssueProject(ctx, db.MoveIssueProjectIn{
					IssueID:       hubTask.ID,
					FromProjectID: srcHub.ID,
					ToProjectID:   dstHub.ID,
					IfMatchRev:    hubTask.Revision,
					Actor:         "admin",
				})
				require.NoError(t, err)

				if withShiftedSourceBaseline {
					// Shift closed_at by 1 second via a same-status issue.updated event
					// so timestamp matching alone cannot match closeEv.
					var closePayload struct {
						ClosedAt string `json:"closed_at"`
					}
					require.NoError(t, json.Unmarshal([]byte(closeEv.Payload), &closePayload))
					origClosedAt, err := db.ParseFederatedTimestamp(closePayload.ClosedAt)
					require.NoError(t, err)
					shiftedClosedAt := origClosedAt.Add(time.Second).UTC().Format(db.EventTimestampFormat)
					updatePayload, err := json.Marshal(map[string]any{
						"status":    "closed",
						"closed_at": shiftedClosedAt,
					})
					require.NoError(t, err)
					updateUID, err := uid.New()
					require.NoError(t, err)
					remoteUpdate := db.RemoteEvent{
						EventUID:          updateUID,
						OriginInstanceUID: spoke.InstanceUID(),
						ProjectUID:        dstHub.UID,
						ProjectName:       dstHub.Name,
						IssueUID:          &localTask.UID,
						Type:              "issue.updated",
						Actor:             "member",
						Payload:           jsontext.Value(updatePayload),
						HLCPhysicalMS:     closeEv.HLCPhysicalMS + 10_000,
						HLCCounter:        1,
						CreatedAt:         origClosedAt.Add(2 * time.Second),
					}
					remoteUpdate.ContentHash, err = db.RemoteEventContentHash(remoteUpdate)
					require.NoError(t, err)
					_, err = hub.InsertRemoteEvent(ctx, dstHub.ID, remoteUpdate)
					require.NoError(t, err)
					require.NoError(t, hub.MaterializeFederatedProject(ctx, dstHub.ID))
				}

				// Purge an unrelated issue in dstHub and refresh dstHub's federation
				// baseline via ProjectFederation so the hub writes a fresh destination
				// issue.snapshot.
				dstGrant, err := hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
					ProjectID:        &dstHub.ID,
					SpokeInstanceUID: spoke.InstanceUID(),
					Actor:            "member",
					Capabilities:     "pull,push",
				})
				require.NoError(t, err)
				dstClient, err := federation.NewClient(ctx, httpHub.URL, dstGrant.Token, client.Opts{})
				require.NoError(t, err)

				purgeTrigger, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: dstHub.ID,
					Title:     "Destination purge trigger",
					Author:    "admin",
				})
				require.NoError(t, err)
				_, err = hub.PurgeIssue(ctx, purgeTrigger.ID, "admin", new("cleanup"))
				require.NoError(t, err)
				dstMeta, err := dstClient.ProjectFederation(ctx, dstHub.ID)
				require.NoError(t, err)
				require.Positive(t, dstMeta.ReplayHorizonEventID)
				page, err := dstClient.PollProjectEvents(ctx, dstHub.ID, max(dstMeta.ReplayHorizonEventID-1, 0), 100)
				require.NoError(t, err)
				sawDestSnapshot := false
				for _, ev := range page.Events {
					if ev.Type == "issue.snapshot" && ev.IssueUID != nil && *ev.IssueUID == localTask.UID {
						sawDestSnapshot = true
					}
					require.NotEqual(t, "issue.close_history", ev.Type, "destination baseline must not emit former-project close body")
				}
				require.True(t, sawDestSnapshot, "destination baseline refresh must emit an issue.snapshot for the moved issue")

				got, err := hub.IssueByUID(ctx, localTask.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.Equal(t, dstHub.ID, got.ProjectID)
				require.Equal(t, "closed", got.Status)
				effective, err := httpd.EffectiveIssueCloseEvent(ctx, hub, got)
				require.NoError(t, err)
				require.NotNil(t, effective, "hub must retain effective close evidence after moving adopted closed issue and refreshing destination baseline")
				require.Equal(t, closeEv.UID, effective.UID)
				require.Contains(t, effective.Payload, "Adopted evidence")
				require.Contains(t, effective.Payload, "abcdef123456")
			})
		}
	}
}

// Contract: when a spoke closes a task offline after the hub closed it, and the
// hub then edits the title and purges another task, the baseline names the hub's
// close. Hub and spoke must report that one close once the offline close arrives,
// and keep reporting it after another purge.
func TestHubAndSpokeAgreeOnCloseWhenOfflineClosePrecedesBaseline(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			hub, spoke := nativeStore(t, backend), nativeStore(t, backend)
			httpHub := nativeHTTP(t, hub)

			project, err := hub.CreateProject(ctx, "example-project")
			require.NoError(t, err)
			rootBinding, err := hub.EnableProjectFederation(ctx, project.ID, "admin")
			require.NoError(t, err)
			grant, err := hub.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
				ProjectID:        &project.ID,
				SpokeInstanceUID: spoke.InstanceUID(),
				Capabilities:     "pull,push",
				Actor:            "member",
			})
			require.NoError(t, err)
			replica, err := spoke.CreateProjectWithUID(ctx, "example-replica", project.UID)
			require.NoError(t, err)
			_, err = spoke.UpsertFederationBinding(ctx, db.FederationBinding{
				ProjectID:            replica.ID,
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
			sync := func() {
				t.Helper()
				binding, err := spoke.FederationBindingByProject(ctx, replica.ID)
				require.NoError(t, err)
				require.NoError(t, federation.SyncFederationOnce(ctx, spoke, binding, cred))
			}
			purgeUnrelated := func(title string) {
				t.Helper()
				unrelated, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "admin"})
				require.NoError(t, err)
				_, err = hub.PurgeIssue(ctx, unrelated.ID, "admin", new("cleanup"))
				require.NoError(t, err)
				// The daemon writes the fresh baseline right after a purge.
				_, _, err = hub.RefreshProjectFederationBaseline(ctx, project.ID, "admin")
				require.NoError(t, err)
			}

			task, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Login fails", Author: "alice"})
			require.NoError(t, err)
			sync()

			_, hubClose, _, err := hub.CloseIssue(ctx, task.ID, "done", "alice", "Closed on the hub", nil)
			require.NoError(t, err)
			replicaTask, err := spoke.IssueByUID(ctx, task.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, offlineClose, _, err := spoke.CloseIssue(ctx, replicaTask.ID, "wontfix", "bob", "Closed offline", nil)
			require.NoError(t, err)

			// Date the title edit explicitly so it always follows the offline close.
			editUID, err := uid.New()
			require.NoError(t, err)
			editorUID, err := uid.New()
			require.NoError(t, err)
			titleEdit := db.RemoteEvent{
				EventUID:          editUID,
				OriginInstanceUID: editorUID,
				ProjectUID:        project.UID,
				ProjectName:       project.Name,
				IssueUID:          &task.UID,
				Type:              "issue.updated",
				Actor:             "alice",
				Payload:           jsontext.Value(`{"title":"Login fails after reset"}`),
				HLCPhysicalMS:     offlineClose.HLCPhysicalMS,
				HLCCounter:        offlineClose.HLCCounter + 1,
				CreatedAt:         offlineClose.CreatedAt,
			}
			titleEdit.ContentHash, err = db.RemoteEventContentHash(titleEdit)
			require.NoError(t, err)
			_, err = hub.InsertRemoteEvent(ctx, project.ID, titleEdit)
			require.NoError(t, err)
			require.NoError(t, hub.MaterializeFederatedProject(ctx, project.ID))

			purgeUnrelated("First purge trigger")
			sync()
			sync()

			requireHubClose := func(stage string) {
				t.Helper()
				for label, store := range map[string]db.Storage{"hub": hub, "spoke": spoke} {
					got, err := store.IssueByUID(ctx, task.UID, db.IncludeDeletedNo)
					require.NoError(t, err)
					require.NotNil(t, got.ClosedReason, "%s %s", label, stage)
					effective, err := httpd.EffectiveIssueCloseEvent(ctx, store, got)
					require.NoError(t, err)
					require.NotNil(t, effective, "%s %s", label, stage)
					assert.Equal(t, "done", *got.ClosedReason, "%s %s", label, stage)
					assert.Equal(t, hubClose.UID, effective.UID, "%s %s", label, stage)
				}
			}
			requireHubClose("after the first purge")
			purgeUnrelated("Second purge trigger")
			sync()
			requireHubClose("after the second purge")
		})
	}
}
