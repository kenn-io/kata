package federation

import (
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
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

func TestSyncFederationPushHeldOlderHubStillPulls(t *testing.T) {
	ctx := t.Context()
	hub, projects := newMoveDeliveryHub(t, "hub-project")
	spoke := newPushHeldSpoke(t, hub, projects[0], "sqlite")
	target, err := url.Parse(hub.URL)
	require.NoError(t, err)
	var upgraded atomic.Bool
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(resp *http.Response) error {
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
	_, err = hub.DB.IssueByUID(ctx, ordinary.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, err = hub.DB.IssueByUID(ctx, local.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
}

func TestSyncFederationPushHeldOlderHubPullFailure(t *testing.T) {
	for _, mode := range []string{"quarantine", "reset", "poll failure"} {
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
					if mode != "poll failure" {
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
			_, event, err := spoke.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: spoke.project.ID, Title: "pending", Author: "worker", Metadata: map[string]jsontext.Value{"deadline_on": jsontext.Value(`"2026-01-15[Europe/Paris]"`)}})
			require.NoError(t, err)
			if mode == "quarantine" {
				_, err = spoke.store.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{ProjectID: spoke.project.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: event.ID, LastEventID: event.ID, EventUIDs: []string{event.UID}, Error: "poison", CreatedAt: time.Now().UTC()})
				require.NoError(t, err)
			}
			err = spoke.sync(t)
			if mode == "quarantine" {
				require.ErrorIs(t, err, ErrFederationPushQuarantined)
				require.ErrorIs(t, err, ErrFederationResetBlockedByQuarantine)
			} else {
				require.ErrorIs(t, err, errFederationPushAwaitsHubUpgrade)
			}
			if mode == "reset" {
				require.ErrorIs(t, err, ErrFederationResetBlockedByPendingPush)
			} else if mode == "poll failure" {
				require.ErrorContains(t, err, "poll failed")
			}
			status, err := spoke.store.FederationSyncStatusByProject(ctx, spoke.project.ID)
			require.NoError(t, err)
			require.NotNil(t, status.LastError)
			if mode != "quarantine" {
				require.Contains(t, *status.LastError, "pending edits wait for the hub to upgrade")
				require.Contains(t, *status.LastError, db.IssueDateZoneEventFeature)
			}
			if mode == "poll failure" {
				require.Contains(t, *status.LastError, "poll failed")
			}
		})
	}
}

func TestSyncFederationPushHeldUsesActivePoll(t *testing.T) {
	for _, active := range []bool{false, true} {
		t.Run(fmt.Sprintf("active=%t", active), func(t *testing.T) {
			ctx := t.Context()
			hub, projects := newMoveDeliveryHub(t, "hub-project")
			spoke := newPushHeldSpoke(t, hub, projects[0], "sqlite")
			target, err := url.Parse(hub.URL)
			require.NoError(t, err)
			var polls atomic.Int64
			proxy := httputil.NewSingleHostReverseProxy(target)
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
			_, event, err := spoke.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: spoke.project.ID, Title: "pending", Author: "worker"})
			require.NoError(t, err)
			_, err = spoke.store.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{ProjectID: spoke.project.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: event.ID, LastEventID: event.ID, EventUIDs: []string{event.UID}, Error: "poison", CreatedAt: time.Now().UTC()})
			require.NoError(t, err)
			issue, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "hub work", Author: "worker"})
			require.NoError(t, err)
			client, err := NewClient(ctx, server.URL, spoke.credential.Token, clientOptsWithDefault(clientpkg.Opts{}))
			require.NoError(t, err)
			held := heldPollFixture(binding.ProjectID, binding.PullCursorEventID, client.heldPollTarget(binding.HubProjectID))
			if active {
				ctx = withHubLongPolls(ctx, held)
			}
			err = SyncFederationOnce(ctx, spoke.store, binding, spoke.credential)
			require.ErrorIs(t, err, ErrFederationPushQuarantined)
			if active {
				require.Zero(t, polls.Load())
			} else {
				_, err = spoke.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				_, err = spoke.store.ActiveFederationQuarantine(ctx, spoke.project.ID, db.FederationQuarantineDirectionPush)
				require.NoError(t, err)
			}
			status, err := spoke.store.FederationSyncStatusByProject(ctx, spoke.project.ID)
			require.NoError(t, err)
			require.NotNil(t, status.LastError)
			require.Contains(t, *status.LastError, "quarantined")
		})
	}
}
