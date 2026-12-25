package federation

import (
	"encoding/json"
	"encoding/json/jsontext"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/testenv"
)

type pushHeldSpoke struct {
	store      db.Storage
	project    db.Project
	credential config.FederationCredential
}

func TestSyncFederationPushHeldSchemaRefusalAfterHubUpgrade(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			hub, projects := newMoveDeliveryHub(t, "hub-project")
			spoke := newPushHeldSpoke(t, hub, projects[0], backend)
			var upgraded atomic.Bool
			spoke.bindThrough(t, hub.URL, nil, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
				if !upgraded.Load() && strings.HasSuffix(r.URL.Path, "/federation/events:ingest") {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(api.ErrorEnvelope{Status: http.StatusBadRequest, Error: api.ErrorBody{Code: "unsupported_federation_schema", Message: "schema_version is newer than hub schema_version"}})
					return
				}
				next.ServeHTTP(w, r)
			})
			source, _, err := spoke.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: spoke.project.ID, Title: "pending", Author: "worker"})
			require.NoError(t, err)
			hubIssue, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "hub work", Author: "worker"})
			require.NoError(t, err)
			err = spoke.sync(t)
			require.ErrorIs(t, err, errFederationPushAwaitsHubUpgrade)
			require.ErrorContains(t, err, "schema_version")
			_, err = spoke.store.IssueByUID(ctx, hubIssue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = spoke.store.ActiveFederationQuarantine(ctx, spoke.project.ID, db.FederationQuarantineDirectionPush)
			require.ErrorIs(t, err, db.ErrNotFound)
			binding, err := spoke.store.FederationBindingByProject(ctx, spoke.project.ID)
			require.NoError(t, err)
			require.Zero(t, binding.PushCursorEventID)
			upgraded.Store(true)
			require.NoError(t, spoke.sync(t))
			_, err = hub.DB.IssueByUID(ctx, source.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
		})
	}
}

func newPushHeldSpoke(t *testing.T, hub *testenv.Env, project db.Project, backend string) *pushHeldSpoke {
	t.Helper()
	store, projects, credentials := newHeldEventSpoke(t, backend, hub, []db.Project{project})
	t.Cleanup(func() { _ = store.Close() })
	return &pushHeldSpoke{store: store, project: projects[0], credential: credentials[project.UID]}
}

func (s *pushHeldSpoke) sync(t *testing.T) error {
	t.Helper()
	binding, err := s.store.FederationBindingByProject(t.Context(), s.project.ID)
	if err != nil {
		return err
	}
	return SyncFederationOnce(t.Context(), s.store, binding, s.credential)
}

func (s *pushHeldSpoke) bindThrough(t *testing.T, hubURL string, modify func(*http.Response) error, serve func(http.ResponseWriter, *http.Request, http.Handler)) {
	t.Helper()
	frontURL := frontFederationHub(t, hubURL, modify, serve)
	binding, err := s.store.FederationBindingByProject(t.Context(), s.project.ID)
	require.NoError(t, err)
	binding.HubURL = frontURL
	_, err = s.store.UpsertFederationBinding(t.Context(), binding)
	require.NoError(t, err)
	s.credential.HubURL = frontURL
}

func TestSyncFederationPushHeldOlderHubStillPulls(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			hub, projects := newMoveDeliveryHub(t, "hub-project")
			spoke := newPushHeldSpoke(t, hub, projects[0], backend)
			var upgraded, failPoll atomic.Bool
			spoke.bindThrough(t, hub.URL, func(resp *http.Response) error {
				if !upgraded.Load() && strings.HasSuffix(resp.Request.URL.Path, "/federation/metadata") {
					resp.Header.Set(feddb.EventFeaturesHeader, db.CronEventFeature)
				}
				return nil
			}, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
				if failPoll.Load() && strings.HasSuffix(r.URL.Path, "/federation/events") {
					http.Error(w, "poll failed", http.StatusInternalServerError)
					return
				}
				next.ServeHTTP(w, r)
			})
			ordinary, _, err := spoke.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: spoke.project.ID, Title: "ordinary", Author: "worker"})
			require.NoError(t, err)
			local, _, err := spoke.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: spoke.project.ID, Title: "zoned", Author: "worker", Metadata: map[string]jsontext.Value{"deadline_on": jsontext.Value(`"2026-01-15[Europe/Paris]"`)}})
			require.NoError(t, err)
			later, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "hub work", Author: "worker"})
			require.NoError(t, err)
			err = spoke.sync(t)
			require.ErrorIs(t, err, errFederationPushAwaitsHubUpgrade)
			_, err = spoke.store.IssueByUID(ctx, later.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			binding, err := spoke.store.FederationBindingByProject(ctx, spoke.project.ID)
			require.NoError(t, err)
			require.Zero(t, binding.PushCursorEventID)
			status, err := spoke.store.FederationSyncStatusByProject(ctx, spoke.project.ID)
			require.NoError(t, err)
			require.NotNil(t, status.LastError)
			require.Contains(t, *status.LastError, "pending edits wait for the hub to upgrade")
			require.Contains(t, *status.LastError, feddb.IssueDateZoneEventFeature)
			if backend == "sqlite" {
				failPoll.Store(true)
				err = spoke.sync(t)
				require.ErrorIs(t, err, errFederationPushAwaitsHubUpgrade)
				require.ErrorContains(t, err, "poll failed")
				status, err = spoke.store.FederationSyncStatusByProject(ctx, spoke.project.ID)
				require.NoError(t, err)
				require.NotNil(t, status.LastError)
				require.Contains(t, *status.LastError, "pending edits wait for the hub to upgrade")
				require.Contains(t, *status.LastError, feddb.IssueDateZoneEventFeature)
				require.Contains(t, *status.LastError, "poll failed")
				failPoll.Store(false)
			}
			upgraded.Store(true)
			require.NoError(t, spoke.sync(t))
			_, err = hub.DB.IssueByUID(ctx, ordinary.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = hub.DB.IssueByUID(ctx, local.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
		})
	}
}

func TestSyncFederationPushHeldQuarantineStillPulls(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			hub, projects := newMoveDeliveryHub(t, "hub-project")
			spoke := newPushHeldSpoke(t, hub, projects[0], backend)
			binding, err := spoke.store.FederationBindingByProject(ctx, spoke.project.ID)
			require.NoError(t, err)
			_, event, err := spoke.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: spoke.project.ID, Title: "pending", Author: "worker"})
			require.NoError(t, err)
			_, err = spoke.store.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{ProjectID: spoke.project.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: event.ID, LastEventID: event.ID, EventUIDs: []string{event.UID}, Error: "poison", CreatedAt: time.Now().UTC()})
			require.NoError(t, err)
			issue, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "hub work", Author: "worker"})
			require.NoError(t, err)
			client, err := NewClient(ctx, spoke.credential.HubURL, spoke.credential.Token, clientOptsWithDefault(clientpkg.Opts{}))
			require.NoError(t, err)
			polls := heldPollFixture(binding.ProjectID, binding.PullCursorEventID, client.heldPollTarget(spoke.credential.HubProjectID))
			require.ErrorIs(t, SyncFederationOnce(withHubLongPolls(ctx, polls), spoke.store, binding, spoke.credential), ErrFederationPushQuarantined)
			_, err = spoke.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = spoke.store.ActiveFederationQuarantine(ctx, spoke.project.ID, db.FederationQuarantineDirectionPush)
			require.NoError(t, err)
			status, err := spoke.store.FederationSyncStatusByProject(ctx, spoke.project.ID)
			require.NoError(t, err)
			require.NotNil(t, status.LastError)
			require.Contains(t, *status.LastError, "quarantined")
		})
	}
}

func TestFederationRunnerPullsWhilePushQuarantined(t *testing.T) {
	ctx := t.Context()
	h := newHubSpokeHarness(t, true)
	binding, err := h.spokeDB.FederationBindingByProject(ctx, h.spokeProject.ID)
	require.NoError(t, err)
	binding.PushEnabled = true
	binding.Actor = "worker"
	_, err = h.spokeDB.UpsertFederationBinding(ctx, binding)
	require.NoError(t, err)
	_, event, err := h.spokeDB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: h.spokeProject.ID, Title: "pending", Author: "worker"})
	require.NoError(t, err)
	_, err = h.spokeDB.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{ProjectID: h.spokeProject.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: event.ID, LastEventID: event.ID, EventUIDs: []string{event.UID}, Error: "poison", CreatedAt: time.Now().UTC()})
	require.NoError(t, err)
	results := make(chan error, 1)
	h.startConfiguredRunner(t, &Runner{DB: h.spokeDB, Interval: 200 * time.Millisecond, OnSpokeResult: func(_ int64, err error) {
		select {
		case results <- err:
		default:
		}
	}})
	select {
	case err := <-results:
		require.ErrorIs(t, err, ErrFederationPushQuarantined)
	case <-time.After(10 * time.Second):
		t.Fatal("the runner did not report the quarantined push")
	}
	issue, _, err := h.hubDB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: h.hubProject.ID, Title: "hub work", Author: "worker"})
	require.NoError(t, err)
	//nolint:kennlint // sleeptest: the runner pulls hub work over HTTP on its interval.
	require.Eventually(t, func() bool {
		_, err := h.spokeDB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
		return err == nil
	}, 10*time.Second, 20*time.Millisecond)
	_, err = h.spokeDB.ActiveFederationQuarantine(ctx, h.spokeProject.ID, db.FederationQuarantineDirectionPush)
	require.NoError(t, err)
	status, err := h.spokeDB.FederationSyncStatusByProject(ctx, h.spokeProject.ID)
	require.NoError(t, err)
	require.NotNil(t, status.LastError)
	require.Contains(t, *status.LastError, "quarantined")
}
