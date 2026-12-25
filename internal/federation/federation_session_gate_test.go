package federation

import (
	"encoding/json/jsontext"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/uid"
)

// A new sender must not expose a run session to a receiver that predates
// the feature, even when that receiver cannot enforce a request header itself.
func TestRunSessionClientPreflight(t *testing.T) {
	for _, relay := range []bool{false, true} {
		for _, capable := range []bool{false, true} {
			t.Run(map[bool]string{false: "direct", true: "relay"}[relay]+map[bool]string{false: "/old", true: "/aware"}[capable], func(t *testing.T) {
				writes := 0
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					assert.Contains(t, r.Header.Get(feddb.EventFeaturesHeader), "cron_run_sessions_v1")
					if r.Method == http.MethodGet {
						assert.Equal(t, "/api/v1/projects/42/federation/metadata", r.URL.Path)
						features := db.CronEventFeature
						if capable {
							features = feddb.MergeEventFeatures(features, feddb.CronRunSessionsEventFeature)
						}
						w.Header().Set(feddb.EventFeaturesHeader, features)
						_, _ = w.Write([]byte(`{}`))
						return
					}
					writes++
					_, _ = w.Write([]byte(`{}`))
				}))
				t.Cleanup(server.Close)
				client, err := NewClient(t.Context(), server.URL, "fixture-token", clientpkg.Opts{})
				require.NoError(t, err)
				payload := jsontext.Value(`{"summary":{"sessions_incomplete":true}}`)
				if relay {
					event := db.RemoteEvent{EventUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", OriginInstanceUID: "01ARZ3NDEKTSV4RRFFQ69G5FAW", ProjectUID: "01ARZ3NDEKTSV4RRFFQ69G5FAX", Type: "cron.run.observed", Actor: "member", HLCPhysicalMS: 1, CreatedAt: time.Unix(1, 0).UTC(), Payload: payload}
					event.ContentHash, err = db.EventContentHash(db.EventHashInput{UID: event.EventUID, OriginInstanceUID: event.OriginInstanceUID, ProjectUID: event.ProjectUID, Type: event.Type, Actor: event.Actor, HLCPhysicalMS: event.HLCPhysicalMS, CreatedAt: event.CreatedAt.Format(db.EventTimestampFormat), Payload: event.Payload})
					require.NoError(t, err)
					var body []byte
					body, err = feddb.EncodeRelaySourceEvent(event)
					require.NoError(t, err)
					envelope, sealErr := feddb.SealRelayEnvelope(db.RelayEnvelope{
						Version: 1, BindingUID: "01HZNQ7VFPK1XGD8R5MABCD4EA", ProjectUID: event.ProjectUID,
						AuthorityUID: "01HZNQ7VFPK1XGD8R5MABCD4EC", SenderInstanceUID: event.OriginInstanceUID,
						ReceiverInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4EE", Epoch: 1, Sequence: 1,
						Stream: db.RelayStreamEvent, Path: []string{event.OriginInstanceUID},
						SourceUID: event.EventUID, SourceHash: event.ContentHash, Body: body,
					})
					require.NoError(t, sealErr)
					_, err = client.AcceptRelayDeliveries(t.Context(), 42, db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: []db.RelayEnvelope{envelope}})
				} else {
					_, err = client.IngestProjectEvents(t.Context(), 42, []api.FederationIngestEventEnvelope{{Type: "cron.run.observed", Payload: payload}})
				}
				if capable {
					require.NoError(t, err)
					assert.Equal(t, 1, writes)
				} else {
					require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
					assert.Zero(t, writes, "old receiver must never receive session-bearing bytes")
				}
			})
		}
	}
}

// During the metadata-vs-ingest race (metadata negotiation succeeded before the
// hub recorded sessions on a run), refusing only the winning session-free run
// update via partial refusal lets the spoke accept and acknowledge unrelated
// issues in the same batch without quarantining them while preserving the hub's
// sessions. Subsequent cron syncs stay held on unsupported_event_features until
// the spoke upgrades, and upgrading completes sync cleanly.
func TestSyncFederationOldSpokeSessionRaceRefusesWinningRunOnly(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			hub, projects := newMoveDeliveryHub(t, "hub-project")
			job, _, err := hub.DB.PutCronJob(ctx, db.PutCronJob{
				ProjectID: projects[0].ID,
				Name:      "Review",
				Actor:     "worker",
				Definition: cron.JobDefinition{
					Version: 1, Kind: "job",
					Trigger: cron.Trigger{Kind: "manual"},
					Action:  cron.Action{Kind: "execute", Prompt: "Review"},
					Issue:   &cron.IssuePolicy{Kind: "per-run", Title: "Review"},
					Overlap: "forbid", Catchup: "skip",
				},
			})
			require.NoError(t, err)
			runUID, err := uid.New()
			require.NoError(t, err)
			started, err := hub.DB.ObserveCronRun(ctx, db.ObserveCronRun{
				ProjectID: projects[0].ID, UID: runUID,
				JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID,
				Actor: "worker", Status: "running", Summary: cron.Summary{Version: 1},
			})
			require.NoError(t, err)

			spoke := newPushHeldSpoke(t, hub, projects[0], backend)
			var upgraded atomic.Bool
			var metadataRaced atomic.Bool
			var pullCalls atomic.Int32
			var ingestCalls atomic.Int32
			spoke.bindThrough(t, hub.URL, nil, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
				if !upgraded.Load() {
					// Simulate an older spoke that does not advertise cron_run_sessions_v1.
					// On the first metadata check, allow it through to reproduce the
					// race where metadata negotiation succeeded before the hub wrote sessions.
					if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/federation/metadata") && metadataRaced.CompareAndSwap(true, false) {
						next.ServeHTTP(w, r)
						return
					}
					r.Header.Set(feddb.EventFeaturesHeader, strings.ReplaceAll(feddb.SupportedEventFeatures, ","+feddb.CronRunSessionsEventFeature, ""))
				}
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/federation/events:ingest") {
					ingestCalls.Add(1)
				}
				if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/federation/events") {
					pullCalls.Add(1)
				}
				next.ServeHTTP(w, r)
			})
			require.NoError(t, spoke.sync(t))

			// Hub records sessions on the run first, so the spoke's later
			// session-free update carries a newer HLC and would win LWW.
			incomplete := true
			_, err = hub.DB.ObserveCronRun(ctx, db.ObserveCronRun{
				ProjectID: projects[0].ID, UID: runUID,
				JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID,
				Actor: "worker", Status: "running",
				ExpectedRevision: started.Run.Revision,
				Summary:          cron.Summary{Version: 1, SessionsIncomplete: &incomplete},
			})
			require.NoError(t, err)

			// Before pulling, the older spoke records a later session-free
			// update on the run and creates an unrelated local issue.
			mirrored, err := spoke.store.CronRun(ctx, spoke.project.ID, runUID)
			require.NoError(t, err)
			spokeUpdate, err := spoke.store.ObserveCronRun(ctx, db.ObserveCronRun{
				ProjectID: spoke.project.ID, UID: runUID,
				JobUID: mirrored.JobUID, DefinitionEventUID: mirrored.DefinitionEventUID,
				Actor: "worker", Status: "succeeded",
				ExpectedRevision: mirrored.Revision,
				Summary:          cron.Summary{Version: 1},
			})
			require.NoError(t, err)
			require.Len(t, spokeUpdate.Events, 1)
			issue1, issue1Ev, err := spoke.store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: spoke.project.ID, Title: "Unrelated spoke issue 1", Author: "worker",
			})
			require.NoError(t, err)

			// Reproduce the metadata-vs-ingest race on the first sync.
			metadataRaced.Store(true)
			pullBefore := pullCalls.Load()
			syncErr := spoke.sync(t)
			require.GreaterOrEqual(t, ingestCalls.Load(), int32(1))
			require.ErrorIs(t, syncErr, errFederationPushUnsupportedEventFeatures)
			require.ErrorContains(t, syncErr, feddb.CronRunSessionsEventFeature)
			require.Greater(t, pullCalls.Load(), pullBefore, "pull must still run after partial session refusal")

			// Unrelated issue uploaded to hub and acknowledged on spoke;
			// incompatible run update stays pending and unquarantined; hub keeps sessions.
			_, err = hub.DB.IssueByUID(ctx, issue1.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			ackedIssue1, err := spoke.store.IsFederationEventAcknowledged(ctx, spoke.project.ID, issue1Ev.UID)
			require.NoError(t, err)
			require.True(t, ackedIssue1, "accepted unrelated event must be acknowledged")
			ackedRun, err := spoke.store.IsFederationEventAcknowledged(ctx, spoke.project.ID, spokeUpdate.Events[0].UID)
			require.NoError(t, err)
			require.False(t, ackedRun, "refused run observation must remain pending")
			quarantines, err := spoke.store.ActiveFederationQuarantinesByProject(ctx, spoke.project.ID)
			require.NoError(t, err)
			require.Empty(t, quarantines, "refused run observation must not quarantine the batch")
			onHub, err := hub.DB.CronRun(ctx, projects[0].ID, runUID)
			require.NoError(t, err)
			require.True(t, onHub.Summary.HasSessions(), "hub must preserve recorded sessions")

			// A repeat sync before upgrade stays held without quarantining and keeps sessions intact.
			syncErr = spoke.sync(t)
			require.ErrorIs(t, syncErr, errFederationPushUnsupportedEventFeatures)
			quarantines, err = spoke.store.ActiveFederationQuarantinesByProject(ctx, spoke.project.ID)
			require.NoError(t, err)
			require.Empty(t, quarantines)
			onHub, err = hub.DB.CronRun(ctx, projects[0].ID, runUID)
			require.NoError(t, err)
			require.True(t, onHub.Summary.HasSessions())

			// After the spoke upgrades to advertise cron_run_sessions_v1, sync completes cleanly.
			upgraded.Store(true)
			require.NoError(t, spoke.sync(t))
			quarantines, err = spoke.store.ActiveFederationQuarantinesByProject(ctx, spoke.project.ID)
			require.NoError(t, err)
			require.Empty(t, quarantines)
		})
	}
}
