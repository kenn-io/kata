package federationapi_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/replica"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/federationsigning/signingpolicy"
)

// A session-bearing adoption probes the hub before any rekey. Session-free
// adoption never probes; that is asserted by the saved-credential matrix below.
func TestAdoptionPreflightBeforeRekeyRefusesUnsupportedHub(t *testing.T) {
	store := daemontest.OpenReplicaServiceStore(t)
	project, err := store.CreateProjectWithUID(t.Context(), "spoke-project", daemontest.ReplicaLocalProjectUID)
	require.NoError(t, err)
	daemontest.AdoptionRun(t, store, project, true)
	gets := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		gets++
		w.Header().Set(db.EventFeaturesHeader, db.CronEventFeature)
		_, _ = fmt.Fprintf(w, `{"project_id":42,"project_uid":%q}`, daemontest.ReplicaHubProjectUID)
	}))
	t.Cleanup(server.Close)
	params := daemontest.AdoptionParams(project, server.URL)
	credentials := daemontest.NewReplicaCredentialStore()
	source := params.Credential
	source.Capabilities = "pull,push"
	credentials.Put(project.UID, source)
	params.HubClientFactory = func(_ context.Context, c config.FederationCredential) (*http.Client, error) {
		require.Equal(t, params.Credential.Token, c.Token)
		return server.Client(), nil
	}
	_, err = replica.EnsureFederationReplica(t.Context(), store, credentials, nil, params)
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	require.Contains(t, err.Error(), "cron_run_sessions_v1")
	require.Equal(t, 1, gets)
	require.Zero(t, credentials.RekeyCalls)
	current, err := store.ProjectByID(t.Context(), project.ID)
	require.NoError(t, err)
	require.Equal(t, project.UID, current.UID)
	_, err = store.FederationBindingByProject(t.Context(), project.ID)
	require.ErrorIs(t, err, db.ErrNotFound)
}

// lateSessionStore models a run row that reaches the store after the preflight
// without crossing the in-process observation admission gate. The HTTP
// observation path is excluded by that gate (see TestCronSessionObservationDuringAdoption),
// but a project merge import (kata import --merge-project, ImportReplay with
// MergeProject) writes cron runs directly in the store, so the adoption
// transaction must still check the baseline it emits.
type lateSessionStore struct {
	*sqlitestore.Store
	before func()
}

func (s *lateSessionStore) AdoptProjectIntoFederation(ctx context.Context, p db.AdoptProjectIntoFederationParams) (db.AdoptProjectIntoFederationResult, error) {
	if s.before != nil {
		f := s.before
		s.before = nil
		f()
	}
	return s.Store.AdoptProjectIntoFederation(ctx, p)
}

func TestAdoptionLateSessionRefusesAndCompatibleRetry(t *testing.T) {
	store := daemontest.OpenReplicaServiceStore(t)
	project, err := store.CreateProjectWithUID(t.Context(), "spoke-project", daemontest.ReplicaLocalProjectUID)
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(db.EventFeaturesHeader, db.SupportedEventFeatures)
		_, _ = fmt.Fprintf(w, `{"project_id":42,"project_uid":%q}`, daemontest.ReplicaHubProjectUID)
	}))
	t.Cleanup(server.Close)
	params := daemontest.AdoptionParams(project, server.URL)
	params.HubClientFactory = func(context.Context, config.FederationCredential) (*http.Client, error) {
		return server.Client(), nil
	}
	credentials := daemontest.NewReplicaCredentialStore()
	source := params.Credential
	source.Capabilities = "pull,push"
	credentials.Put(project.UID, source)
	wrapped := &lateSessionStore{Store: store, before: func() { daemontest.AdoptionRun(t, store, project, true) }}
	// The store's own refusal reaches the service. That the refusal leaves the
	// project, binding, events and cursor untouched is owned by the dbtest
	// conformance check, on both backends.
	_, err = replica.EnsureFederationReplica(t.Context(), wrapped, credentials, nil, params)
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	require.Contains(t, err.Error(), "unsupported event features")
	_, err = replica.EnsureFederationReplica(t.Context(), wrapped, credentials, nil, params)
	require.NoError(t, err)
}

func TestAdoptionRelaySessionsRefusedWithoutHubProbe(t *testing.T) {
	store := daemontest.OpenReplicaServiceStore(t)
	project, err := store.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	daemontest.AdoptionRun(t, store, project, true)
	params := daemontest.RelayReplicaParams(t, store)
	params.ProjectName = project.Name
	params.AdoptExisting = true
	calls := 0
	params.HubClientFactory = func(context.Context, config.FederationCredential) (*http.Client, error) { calls++; return nil, nil }
	_, err = replica.EnsureFederationReplica(t.Context(), store, daemontest.NewReplicaCredentialStore(), nil, params)
	require.ErrorIs(t, err, replica.ErrFederationReplicaBindingConflict)
	require.Contains(t, err.Error(), "session evidence")
	var classified *replica.FederationReplicaError
	require.ErrorAs(t, err, &classified)
	require.Contains(t, classified.Hint(), "compatible direct hub")
	require.Zero(t, calls)
	_, err = store.FederationBindingByProject(t.Context(), project.ID)
	require.ErrorIs(t, err, db.ErrNotFound)
}

func TestAdoptionPreflightUsesEffectiveSigningAndChecksIdentity(t *testing.T) {
	store := daemontest.OpenReplicaServiceStore(t)
	project, err := store.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	daemontest.AdoptionRun(t, store, project, true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(db.EventFeaturesHeader, db.SupportedEventFeatures)
		_, _ = fmt.Fprint(w, `{"project_id":42,"project_uid":"wrong"}`)
	}))
	t.Cleanup(server.Close)
	params := daemontest.AdoptionParams(project, server.URL)
	existing := params.Credential
	existing.Capabilities = "pull,push"
	existing.Signing = &signingpolicy.Source{KeyID: "example", HubURL: server.URL}
	credentials := daemontest.NewReplicaCredentialStore()
	credentials.Put(daemontest.ReplicaHubProjectUID, existing)
	calls := 0
	params.HubClientFactory = func(_ context.Context, c config.FederationCredential) (*http.Client, error) {
		calls++
		require.Equal(t, existing.Signing, c.Signing)
		require.Equal(t, existing.Token, c.Token)
		return server.Client(), nil
	}
	_, err = replica.EnsureFederationReplica(t.Context(), store, credentials, nil, params)
	require.ErrorIs(t, err, replica.ErrFederationReplicaBindingConflict)
	require.Equal(t, 1, calls)
	require.Zero(t, credentials.RekeyCalls)
	require.Zero(t, credentials.StoreCalls)
}

func TestAdoptionSameUIDSessionBaselineAndBoundRejoin(t *testing.T) {
	store := daemontest.OpenReplicaServiceStore(t)
	project, err := store.CreateProjectWithUID(t.Context(), "spoke-project", daemontest.ReplicaHubProjectUID)
	require.NoError(t, err)
	daemontest.AdoptionRun(t, store, project, true)
	gets := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		gets++
		w.Header().Set(db.EventFeaturesHeader, db.SupportedEventFeatures)
		_, _ = fmt.Fprintf(w, `{"project_id":42,"project_uid":%q}`, daemontest.ReplicaHubProjectUID)
	}))
	t.Cleanup(server.Close)
	params := daemontest.AdoptionParams(project, server.URL)
	params.HubClientFactory = func(context.Context, config.FederationCredential) (*http.Client, error) { return server.Client(), nil }
	credentials := daemontest.NewReplicaCredentialStore()
	result, err := replica.EnsureFederationReplica(t.Context(), store, credentials, nil, params)
	require.NoError(t, err)
	require.True(t, result.Adopted)
	require.Equal(t, 1, gets)
	_, err = replica.EnsureFederationReplica(t.Context(), store, credentials, nil, params)
	require.NoError(t, err)
	require.Equal(t, 1, gets)
}

func TestAdoptionPreflightSyncMappings(t *testing.T) {
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	project, err := store.CreateProjectWithUID(ctx, "spoke-project", daemontest.ReplicaLocalProjectUID)
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Imported", Author: "alice"})
	require.NoError(t, err)
	binding, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "github", SourceKey: "github:R", RemoteID: "R", DisplayName: "o/r", Config: []byte(`{}`), IntervalSeconds: 60})
	require.NoError(t, err)
	_, err = store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: project.ID, IssueID: &issue.ID, Source: binding.SourceKey, ExternalID: "I1", ObjectType: "issue"})
	require.NoError(t, err)
	_, err = store.DisableIssueSyncBindingByID(ctx, binding.ID)
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"project_id":42,"project_uid":%q}`, daemontest.ReplicaHubProjectUID)
	}))
	t.Cleanup(server.Close)
	params := daemontest.AdoptionParams(project, server.URL)
	params.HubClientFactory = func(context.Context, config.FederationCredential) (*http.Client, error) { return server.Client(), nil }
	credentials := daemontest.NewReplicaCredentialStore()
	credentials.Put(project.UID, params.Credential)
	_, err = replica.EnsureFederationReplica(ctx, store, credentials, nil, params)
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	require.ErrorContains(t, err, db.AdoptionMappingsFeature)
	params = daemontest.RelayReplicaParams(t, store)
	params.ProjectName = project.Name
	params.AdoptExisting = true
	_, err = replica.EnsureFederationReplica(ctx, store, credentials, nil, params)
	require.ErrorContains(t, err, "cannot be adopted through a relay")
	require.Zero(t, credentials.RekeyCalls)
	current, err := store.ProjectByID(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, project.UID, current.UID)
}

func TestAdoptionQueuedStatusConflict(t *testing.T) {
	ctx := t.Context()
	source := daemontest.OpenReplicaServiceStore(t)
	project, err := source.CreateProject(ctx, "laptop")
	require.NoError(t, err)
	b, err := source.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "github", SourceKey: "github:R", RemoteID: "R", DisplayName: "o/r", Config: []byte(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
	require.NoError(t, err)
	at := time.Now().UTC()
	_, _, err = source.ImportBatch(ctx, db.ImportBatchParams{ProjectID: project.ID, Actor: "operator", Source: b.SourceKey, Items: []db.ImportItem{{ExternalID: "I1", Title: "First", Author: "alice", Status: "open", CreatedAt: at, UpdatedAt: at}}})
	require.NoError(t, err)
	m, err := source.ImportMappingBySource(ctx, project.ID, b.SourceKey, "issue", "I1")
	require.NoError(t, err)
	_, _, _, err = source.CloseIssue(ctx, *m.IssueID, "done", "operator", "Fixed", nil)
	require.NoError(t, err)
	_, err = source.DisableIssueSyncBindingByID(ctx, b.ID)
	require.NoError(t, err)

	_, err = source.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{ProjectID: project.ID, HubURL: "https://daemon.example", HubProjectID: 42, HubProjectUID: daemontest.ReplicaHubProjectUID, Actor: "operator", HubEventFeatures: db.SupportedEventFeatures})
	require.ErrorContains(t, err, "status change is queued")
	var response *api.APIError
	require.ErrorAs(t, replica.FederationReplicaAPIError(err), &response)
	require.Equal(t, http.StatusConflict, response.Status)
	require.Contains(t, response.Hint, "enable sync")
}
