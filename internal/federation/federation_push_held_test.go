package federation

import (
	"context"
	"encoding/json/jsontext"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

type pushHeldSpoke struct {
	store      db.Storage
	project    db.Project
	credential config.FederationCredential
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

func TestSyncFederationPushHeldQuarantineStillPulls(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			hub, projects := newMoveDeliveryHub(t, "hub-project")
			spoke := newPushHeldSpoke(t, hub, projects[0], backend)
			_, event, err := spoke.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: spoke.project.ID, Title: "pending", Author: "worker"})
			require.NoError(t, err)
			_, err = spoke.store.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{ProjectID: spoke.project.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: event.ID, LastEventID: event.ID, EventUIDs: []string{event.UID}, Error: "poison", CreatedAt: time.Now().UTC()})
			require.NoError(t, err)
			issue, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "hub work", Author: "worker"})
			require.NoError(t, err)
			require.ErrorIs(t, spoke.sync(t), ErrFederationPushQuarantined)
			_, err = spoke.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = spoke.store.ActiveFederationQuarantine(ctx, spoke.project.ID, db.FederationQuarantineDirectionPush)
			require.NoError(t, err)
			binding, err := spoke.store.FederationBindingByProject(ctx, spoke.project.ID)
			require.NoError(t, err)
			require.Zero(t, binding.PushCursorEventID)
			status, err := spoke.store.FederationSyncStatusByProject(ctx, spoke.project.ID)
			require.NoError(t, err)
			require.NotNil(t, status.LastError)
			require.Contains(t, *status.LastError, "quarantined")
		})
	}
}

func TestSyncFederationPushHeldOlderHubStillPulls(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			hub, projects := newMoveDeliveryHub(t, "hub-project")
			spoke := newPushHeldSpoke(t, hub, projects[0], backend)
			target, err := url.Parse(hub.URL)
			require.NoError(t, err)
			var upgraded atomic.Bool
			var probes atomic.Int64
			proxy := httputil.NewSingleHostReverseProxy(target)
			proxy.ModifyResponse = func(resp *http.Response) error {
				if strings.HasSuffix(resp.Request.URL.Path, "/federation/metadata") {
					probes.Add(1)
				}
				if !upgraded.Load() && strings.HasSuffix(resp.Request.URL.Path, "/federation/metadata") {
					resp.Header.Set(db.EventFeaturesHeader, db.CronEventFeature)
				}
				return nil
			}
			server := httptest.NewServer(proxy)
			t.Cleanup(server.Close)
			binding, err := spoke.store.FederationBindingByProject(ctx, spoke.project.ID)
			require.NoError(t, err)
			binding.HubURL = server.URL
			_, err = spoke.store.UpsertFederationBinding(ctx, binding)
			require.NoError(t, err)
			cred := spoke.credential
			cred.HubURL = server.URL
			spoke.credential = cred
			ordinary, _, err := spoke.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: spoke.project.ID, Title: "ordinary", Author: "worker"})
			require.NoError(t, err)
			local, _, err := spoke.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: spoke.project.ID, Title: "zoned", Author: "worker", Metadata: map[string]jsontext.Value{"deadline_on": jsontext.Value(`"2026-01-15[Europe/Paris]"`)}})
			require.NoError(t, err)
			later, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "hub work", Author: "worker"})
			require.NoError(t, err)
			err = spoke.sync(t)
			require.EqualValues(t, 1, probes.Load())
			require.ErrorIs(t, err, errFederationPushAwaitsHubUpgrade)
			require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
			_, err = spoke.store.IssueByUID(ctx, later.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			binding, err = spoke.store.FederationBindingByProject(ctx, spoke.project.ID)
			require.NoError(t, err)
			require.Zero(t, binding.PushCursorEventID)
			_, err = hub.DB.IssueByUID(ctx, ordinary.UID, db.IncludeDeletedNo)
			require.ErrorIs(t, err, db.ErrNotFound)
			status, err := spoke.store.FederationSyncStatusByProject(ctx, spoke.project.ID)
			require.NoError(t, err)
			require.NotNil(t, status.LastError)
			require.Contains(t, *status.LastError, "pending edits wait for the hub to upgrade")
			require.Contains(t, *status.LastError, db.IssueDateZoneEventFeature)
			upgraded.Store(true)
			require.NoError(t, spoke.sync(t))
			require.EqualValues(t, 2, probes.Load())
			_, err = hub.DB.IssueByUID(ctx, ordinary.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = hub.DB.IssueByUID(ctx, local.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
		})
	}
}

func TestSyncFederationPushHeldQuarantineBlocksReset(t *testing.T) {
	ctx := t.Context()
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"events":[],"next_after_id":0,"reset_required":true}`))
	}))
	t.Cleanup(hub.Close)
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: 42, HubProjectUID: project.UID, Enabled: true, PushEnabled: true, Actor: "worker"})
	require.NoError(t, err)
	issue, event, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "pending", Author: "worker"})
	require.NoError(t, err)
	_, err = spoke.DB.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{ProjectID: project.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: event.ID, LastEventID: event.ID, EventUIDs: []string{event.UID}, Error: "poison", CreatedAt: time.Now().UTC()})
	require.NoError(t, err)
	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{HubURL: hub.URL, HubProjectID: 42, Token: "token"})
	require.ErrorIs(t, err, ErrFederationPushQuarantined)
	require.ErrorIs(t, err, ErrFederationResetBlockedByQuarantine)
	_, err = spoke.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	after, err := spoke.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, binding.PushCursorEventID, after.PushCursorEventID)
	require.Equal(t, binding.PullCursorEventID, after.PullCursorEventID)
}

func TestSyncFederationPushHeldOlderHubReplyStillPulls(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			hub, projects := newMoveDeliveryHub(t, "hub-project")
			spoke := newPushHeldSpoke(t, hub, projects[0], backend)
			issue, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "discussion", Author: "worker"})
			require.NoError(t, err)
			comment, _, err := hub.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "original"})
			require.NoError(t, err)
			require.NoError(t, spoke.sync(t))
			local, err := spoke.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, _, err = spoke.store.CreateComment(ctx, db.CreateCommentParams{IssueID: local.ID, Author: "worker", Body: "reply", ReplyToUID: comment.UID, ReplyKind: "reply"})
			require.NoError(t, err)
			target, err := url.Parse(hub.URL)
			require.NoError(t, err)
			proxy := httputil.NewSingleHostReverseProxy(target)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/events:ingest") {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"status":400,"error":{"code":"unsupported_federation_schema","message":"schema version is newer than hub"}}`))
					return
				}
				proxy.ServeHTTP(w, r)
			}))
			t.Cleanup(server.Close)
			binding, err := spoke.store.FederationBindingByProject(ctx, spoke.project.ID)
			require.NoError(t, err)
			binding.HubURL = server.URL
			_, err = spoke.store.UpsertFederationBinding(ctx, binding)
			require.NoError(t, err)
			cred := spoke.credential
			cred.HubURL = server.URL
			spoke.credential = cred
			later, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "hub work", Author: "worker"})
			require.NoError(t, err)
			err = spoke.sync(t)
			require.ErrorIs(t, err, errFederationPushAwaitsHubUpgrade)
			require.ErrorContains(t, err, "schema version is newer than hub")
			_, err = spoke.store.IssueByUID(ctx, later.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = spoke.store.ActiveFederationQuarantine(ctx, spoke.project.ID, db.FederationQuarantineDirectionPush)
			require.ErrorIs(t, err, db.ErrNotFound)
		})
	}
}

func TestSyncFederationPushHeldOlderHubPullFailure(t *testing.T) {
	for _, mode := range []string{"reset", "poll failure"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			hub, projects := newMoveDeliveryHub(t, "hub-project")
			spoke := newPushHeldSpoke(t, hub, projects[0], "sqlite")
			target, err := url.Parse(hub.URL)
			require.NoError(t, err)
			proxy := httputil.NewSingleHostReverseProxy(target)
			proxy.ModifyResponse = func(resp *http.Response) error {
				if strings.HasSuffix(resp.Request.URL.Path, "/federation/metadata") {
					resp.Header.Set(db.EventFeaturesHeader, db.CronEventFeature)
				}
				return nil
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/federation/events") {
					if mode == "reset" {
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(`{"events":[],"next_after_id":0,"reset_required":true}`))
					} else {
						http.Error(w, "poll failed", http.StatusInternalServerError)
					}
					return
				}
				proxy.ServeHTTP(w, r)
			}))
			t.Cleanup(server.Close)
			binding, err := spoke.store.FederationBindingByProject(ctx, spoke.project.ID)
			require.NoError(t, err)
			binding.HubURL = server.URL
			_, err = spoke.store.UpsertFederationBinding(ctx, binding)
			require.NoError(t, err)
			spoke.credential.HubURL = server.URL
			local, event, err := spoke.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: spoke.project.ID, Title: "pending", Author: "worker", Metadata: map[string]jsontext.Value{"deadline_on": jsontext.Value(`"2026-01-15[Europe/Paris]"`)}})
			require.NoError(t, err)
			err = spoke.sync(t)
			require.ErrorIs(t, err, errFederationPushAwaitsHubUpgrade)
			if mode == "reset" {
				require.ErrorIs(t, err, ErrFederationResetBlockedByPendingPush)
			} else {
				require.ErrorContains(t, err, "poll failed")
			}
			_, err = spoke.store.IssueByUID(ctx, local.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			after, err := spoke.store.FederationBindingByProject(ctx, spoke.project.ID)
			require.NoError(t, err)
			require.Equal(t, binding.PushCursorEventID, after.PushCursorEventID)
			require.Equal(t, binding.PullCursorEventID, after.PullCursorEventID)
			pending, err := spoke.store.PendingFederationPushEvents(ctx, spoke.project.ID, spoke.store.InstanceUID(), after.PushCursorEventID, 100)
			require.NoError(t, err)
			require.Len(t, pending, 1)
			require.Equal(t, event.UID, pending[0].UID)
			status, err := spoke.store.FederationSyncStatusByProject(ctx, spoke.project.ID)
			require.NoError(t, err)
			require.NotNil(t, status.LastError)
			require.Contains(t, *status.LastError, "pending edits wait for the hub to upgrade")
			require.Contains(t, *status.LastError, db.IssueDateZoneEventFeature)
			if mode == "poll failure" {
				require.Contains(t, *status.LastError, "poll failed")
			}
		})
	}
}

func TestPushHeldLocalUnsupportedEventDoesNotClaimHubUpgrade(t *testing.T) {
	ctx := t.Context()
	client, err := NewClient(ctx, "http://127.0.0.1:1", "token", clientpkg.Opts{})
	require.NoError(t, err)
	_, err = client.IngestProjectEvents(ctx, 42, []api.FederationIngestEventEnvelope{{Type: "unknown.event", Payload: jsontext.Value(`{}`)}})
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	require.NotErrorIs(t, err, errFederationPushAwaitsHubUpgrade)
}

type unknownWireEventStore struct{ db.Storage }

func (s unknownWireEventStore) PendingFederationPushEvents(ctx context.Context, projectID int64, origin string, afterID int64, limit int) ([]db.Event, error) {
	events, err := s.Storage.PendingFederationPushEvents(ctx, projectID, origin, afterID, limit)
	if len(events) > 0 {
		events[0].Type = "unknown.event"
	}
	return events, err
}

func TestSyncFederationLocalUnsupportedEventDoesNotPull(t *testing.T) {
	ctx := t.Context()
	hub, projects := newMoveDeliveryHub(t, "hub-project")
	spoke := newMoveDeliverySpoke(t, hub, projects)
	_, _, err := spoke.env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: spoke.projects[0].ID, Title: "pending", Author: "worker"})
	require.NoError(t, err)
	later, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "hub work", Author: "worker"})
	require.NoError(t, err)
	binding, err := spoke.env.DB.FederationBindingByProject(ctx, spoke.projects[0].ID)
	require.NoError(t, err)
	err = SyncFederationOnce(ctx, unknownWireEventStore{spoke.env.DB}, binding, spoke.credentials[projects[0].UID], spoke.credentials)
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	require.NotErrorIs(t, err, errFederationPushAwaitsHubUpgrade)
	_, err = spoke.env.DB.IssueByUID(ctx, later.UID, db.IncludeDeletedNo)
	require.ErrorIs(t, err, db.ErrNotFound)
}

func TestSyncFederationPushHeldUsesActivePoll(t *testing.T) {
	for _, mode := range []string{"quarantine", "older hub"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			hub, projects := newMoveDeliveryHub(t, "hub-project")
			spoke := newPushHeldSpoke(t, hub, projects[0], "sqlite")
			target, err := url.Parse(hub.URL)
			require.NoError(t, err)
			var polls atomic.Int64
			proxy := httputil.NewSingleHostReverseProxy(target)
			proxy.ModifyResponse = func(resp *http.Response) error {
				if mode == "older hub" && strings.HasSuffix(resp.Request.URL.Path, "/federation/metadata") {
					resp.Header.Set(db.EventFeaturesHeader, db.CronEventFeature)
				}
				return nil
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/federation/events") {
					polls.Add(1)
				}
				proxy.ServeHTTP(w, r)
			}))
			t.Cleanup(server.Close)
			binding, err := spoke.store.FederationBindingByProject(ctx, spoke.project.ID)
			require.NoError(t, err)
			binding.HubURL = server.URL
			_, err = spoke.store.UpsertFederationBinding(ctx, binding)
			require.NoError(t, err)
			spoke.credential.HubURL = server.URL
			params := db.CreateIssueParams{ProjectID: spoke.project.ID, Title: "pending", Author: "worker"}
			if mode == "older hub" {
				params.Metadata = map[string]jsontext.Value{"deadline_on": jsontext.Value(`"2026-01-15[Europe/Paris]"`)}
			}
			_, event, err := spoke.store.CreateIssue(ctx, params)
			require.NoError(t, err)
			if mode == "quarantine" {
				_, err = spoke.store.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{ProjectID: spoke.project.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: event.ID, LastEventID: event.ID, EventUIDs: []string{event.UID}, Error: "poison", CreatedAt: time.Now().UTC()})
				require.NoError(t, err)
			}
			client, err := NewClient(ctx, server.URL, spoke.credential.Token, clientOptsWithDefault(clientpkg.Opts{}))
			require.NoError(t, err)
			held := heldPollFixture(binding.ProjectID, binding.PullCursorEventID, client.heldPollTarget(binding.HubProjectID))
			err = SyncFederationOnce(withHubLongPolls(ctx, held), spoke.store, binding, spoke.credential)
			if mode == "quarantine" {
				require.ErrorIs(t, err, ErrFederationPushQuarantined)
			} else {
				require.ErrorIs(t, err, errFederationPushAwaitsHubUpgrade)
			}
			require.Zero(t, polls.Load())
			status, err := spoke.store.FederationSyncStatusByProject(ctx, spoke.project.ID)
			require.NoError(t, err)
			require.NotNil(t, status.LastError)
			if mode == "quarantine" {
				require.Contains(t, *status.LastError, "quarantined")
			} else {
				require.Contains(t, *status.LastError, "pending edits wait for the hub to upgrade")
			}
		})
	}
}
