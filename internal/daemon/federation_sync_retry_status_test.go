package daemon_test

import (
	"context"
	"crypto/ed25519"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/uid"
)

// Both federation status routes show a spoke binding the runner is holding
// back, and why, and leave other bindings without a retry block.
func TestFederationStatusShowsSyncRetry(t *testing.T) {
	ctx := t.Context()
	t.Setenv("KATA_HOME", t.TempDir())
	store, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	newSpoke := func(name string, hubProjectID int64) db.Project {
		project, err := store.CreateProject(ctx, name)
		require.NoError(t, err)
		_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
			HubProjectID: hubProjectID, HubProjectUID: project.UID, ReplayHorizonEventID: 1, Enabled: true, PushEnabled: true, Actor: "tester",
		})
		require.NoError(t, err)
		return project
	}
	refused := newSpoke("refused-project", 42)
	healthy := newSpoke("healthy-project", 43)
	relay := newSpoke("relay-project", 44)
	rootUID, err := uid.New()
	require.NoError(t, err)
	bindingUID, err := uid.New()
	require.NoError(t, err)
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{
		ProjectUID: relay.UID, AuthorityUID: rootUID,
		KeyID: db.RootPublicKeyID(public), PublicKey: public,
	}))
	_, err = store.SetRelayBindingConfig(ctx, relay.ID, db.RelayBindingConfig{
		ProtocolVersion: db.RelayProtocolVersion, BindingUID: bindingUID,
		UpstreamInstanceUID: rootUID, AuthorityUID: rootUID,
		HubPath: []string{rootUID, store.InstanceUID()}, LocalActor: "tester", ResetEpoch: 1,
	})
	require.NoError(t, err)
	next := time.Date(2026, 1, 1, 0, 15, 0, 0, time.UTC)
	retry := api.FederationSyncRetry{Reason: "refused", HTTPStatus: http.StatusForbidden, Failures: 5, NextAttemptAt: next}
	var pauseHubs sync.Map

	server := daemon.NewServer(daemon.ServerConfig{
		DB:   store,
		Auth: config.AuthConfig{Token: "bootstrap-test-token", RequireTokenIdentity: true},
		FederationSyncRetry: func(projectID int64, hubURL string) (api.FederationSyncRetry, bool) {
			pauseHubs.Store(projectID, hubURL)
			return retry, projectID == refused.ID
		},
	})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)
	read := func(path string) map[int64]api.FederationProjectStatus {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, httpServer.URL+path, nil)
		require.NoError(t, err)
		request.Header.Set("Authorization", "Bearer bootstrap-test-token")
		response, err := httpServer.Client().Do(request)
		require.NoError(t, err)
		defer func() { _ = response.Body.Close() }()
		require.Equal(t, http.StatusOK, response.StatusCode)
		var body api.FederationStatusBody
		require.NoError(t, json.UnmarshalRead(response.Body, &body))
		statuses := map[int64]api.FederationProjectStatus{}
		for _, status := range body.Statuses {
			statuses[status.ProjectID] = status
		}
		return statuses
	}

	all := read("/api/v1/federation/status")
	require.Equal(t, &retry, all[refused.ID].SyncRetry)
	require.Nil(t, all[healthy.ID].SyncRetry)
	hub := func(projectID int64) any {
		got, _ := pauseHubs.Load(projectID)
		return got
	}
	require.Equal(t, "https://hub.example", hub(healthy.ID), "a spoke's own hub is asked about its pause")
	require.Empty(t, hub(relay.ID), "a relay binding is never held by a hub pause")
	one := read(fmt.Sprintf("/api/v1/projects/%d/federation/status?omit_errors=true", refused.ID))
	require.Equal(t, &retry, one[refused.ID].SyncRetry, "the schedule is not error text")
}

// savedRetryStore stands in for a PostgreSQL daemon that is not the runner
// leader: its runner holds nothing, and the database holds the leader's copy.
type savedRetryStore struct {
	db.Storage
	data map[int64]api.FederationSyncRetry
	err  error
}

func (s savedRetryStore) FederationSyncRetries(context.Context) (map[int64]api.FederationSyncRetry, error) {
	return s.data, s.err
}

func TestFederationStatusShowsSavedSyncRetry(t *testing.T) {
	ctx := t.Context()
	t.Setenv("KATA_HOME", t.TempDir())
	store, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	spoke := func(name string, hubProjectID int64) db.Project {
		project, err := store.CreateProject(ctx, name)
		require.NoError(t, err)
		_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
			HubProjectID: hubProjectID, HubProjectUID: project.UID, ReplayHorizonEventID: 1, Enabled: true,
		})
		require.NoError(t, err)
		return project
	}
	held, paused := spoke("held-project", 42), spoke("paused-project", 43)
	// The saved holds are long past: they stay until the runner retries, and a
	// failed save can leave an old one until the next successful save.
	past := time.Date(2020, 1, 1, 0, 15, 0, 0, time.UTC)
	refused := api.FederationSyncRetry{Reason: "refused", HTTPStatus: http.StatusForbidden, Failures: 5, NextAttemptAt: past}
	pause := api.FederationSyncRetry{Reason: "unavailable", HTTPStatus: http.StatusTooManyRequests, NextAttemptAt: past}
	saved := map[int64]api.FederationSyncRetry{held.ID: refused, paused.ID: pause}
	live := api.FederationSyncRetry{Reason: "unavailable", HTTPStatus: http.StatusServiceUnavailable, Failures: 1, NextAttemptAt: past.Add(time.Hour)}

	read := func(t *testing.T, store savedRetryStore, liveRetry func(int64, string) (api.FederationSyncRetry, bool)) map[int64]api.FederationProjectStatus {
		t.Helper()
		server := daemon.NewServer(daemon.ServerConfig{
			DB:                  store,
			Auth:                config.AuthConfig{Token: "bootstrap-test-token", RequireTokenIdentity: true},
			FederationSyncRetry: liveRetry,
		})
		t.Cleanup(func() { require.NoError(t, server.Close()) })
		httpServer := httptest.NewServer(server.Handler())
		t.Cleanup(httpServer.Close)
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, httpServer.URL+"/api/v1/federation/status", nil)
		require.NoError(t, err)
		request.Header.Set("Authorization", "Bearer bootstrap-test-token")
		response, err := httpServer.Client().Do(request)
		require.NoError(t, err)
		defer func() { _ = response.Body.Close() }()
		require.Equal(t, http.StatusOK, response.StatusCode)
		var body api.FederationStatusBody
		require.NoError(t, json.UnmarshalRead(response.Body, &body))
		statuses := map[int64]api.FederationProjectStatus{}
		for _, status := range body.Statuses {
			statuses[status.ProjectID] = status
		}
		return statuses
	}

	got := read(t, savedRetryStore{Storage: store, data: saved}, nil)
	require.Equal(t, &refused, got[held.ID].SyncRetry, "a hold past its time still shows")
	require.Equal(t, &pause, got[paused.ID].SyncRetry, "a hub pause shows with no attempts of its own")

	got = read(t, savedRetryStore{Storage: store, data: saved}, func(projectID int64, _ string) (api.FederationSyncRetry, bool) {
		return live, projectID == held.ID
	})
	require.Equal(t, &live, got[held.ID].SyncRetry, "the live hold wins")
	require.Equal(t, &pause, got[paused.ID].SyncRetry)

	for name, unreadable := range map[string]savedRetryStore{
		"empty":       {Storage: store},
		"failed read": {Storage: store, err: errors.New("read failed")},
	} {
		got = read(t, unreadable, nil)
		require.Len(t, got, 2, name)
		require.Nil(t, got[held.ID].SyncRetry, name)
		require.Nil(t, got[paused.ID].SyncRetry, name)
	}
}

type countingRetryStore struct {
	db.Storage
	reads *int
}

func (s countingRetryStore) FederationSyncRetries(context.Context) (map[int64]api.FederationSyncRetry, error) {
	*s.reads++
	return nil, nil
}

// A status response with no spoke binding has nothing to attach a saved hold
// to, so it skips the database read.
func TestFederationStatusWithoutSpokeSkipsSavedSyncRetryRead(t *testing.T) {
	ctx := t.Context()
	t.Setenv("KATA_HOME", t.TempDir())
	store, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	reads := 0
	server := daemon.NewServer(daemon.ServerConfig{
		DB:   countingRetryStore{Storage: store, reads: &reads},
		Auth: config.AuthConfig{Token: "bootstrap-test-token", RequireTokenIdentity: true},
	})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, httpServer.URL+"/api/v1/federation/status", nil)
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer bootstrap-test-token")
	response, err := httpServer.Client().Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Zero(t, reads)
}
