package federationapi_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/replica"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/federationsigning/signingpolicy"
)

var adoptionPreflightCases = []struct {
	feature string
	setup   func(*testing.T, db.Storage, db.Project)
}{
	{"cron_run_sessions_v1", func(t *testing.T, store db.Storage, project db.Project) {
		daemontest.AdoptionRun(t, store, project, true)
	}},
	{db.AdoptionMappingsFeature, setupMappedAdoption},
	{db.AdoptionClosesEventFeature, setupClosedAdoption},
}

func TestAdoptionPreflightBeforeRekeyRefusesUnsupportedHub(t *testing.T) {
	for _, tc := range adoptionPreflightCases {
		t.Run(tc.feature, func(t *testing.T) {
			store := daemontest.OpenReplicaServiceStore(t)
			project, err := store.CreateProjectWithUID(t.Context(), "spoke-project", daemontest.ReplicaLocalProjectUID)
			require.NoError(t, err)
			tc.setup(t, store, project)
			history, err := store.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
			require.NoError(t, err)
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
			require.Contains(t, err.Error(), tc.feature)
			require.Equal(t, 1, gets)
			require.Zero(t, credentials.RekeyCalls)
			after, err := store.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
			require.NoError(t, err)
			require.Equal(t, history, after)
			current, err := store.ProjectByID(t.Context(), project.ID)
			require.NoError(t, err)
			require.Equal(t, project.UID, current.UID)
			_, err = store.FederationBindingByProject(t.Context(), project.ID)
			require.ErrorIs(t, err, db.ErrNotFound)
		})
	}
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
	for _, tc := range adoptionPreflightCases {
		if tc.feature == db.AdoptionClosesEventFeature {
			continue // closing records stay local, so a relay join succeeds
		}
		t.Run(tc.feature, func(t *testing.T) {
			store := daemontest.OpenReplicaServiceStore(t)
			project, err := store.CreateProject(t.Context(), "spoke-project")
			require.NoError(t, err)
			tc.setup(t, store, project)
			params := daemontest.RelayReplicaParams(t, store)
			params.ProjectName = project.Name
			params.AdoptExisting = true
			calls := 0
			params.HubClientFactory = func(context.Context, config.FederationCredential) (*http.Client, error) { calls++; return nil, nil }
			_, err = replica.EnsureFederationReplica(t.Context(), store, daemontest.NewReplicaCredentialStore(), nil, params)
			require.ErrorIs(t, err, replica.ErrFederationReplicaBindingConflict)
			require.Contains(t, err.Error(), "cannot be adopted through a relay")
			var classified *replica.FederationReplicaError
			require.ErrorAs(t, err, &classified)
			require.Contains(t, classified.Hint(), "compatible direct hub")
			require.Zero(t, calls)
			_, err = store.FederationBindingByProject(t.Context(), project.ID)
			require.ErrorIs(t, err, db.ErrNotFound)
		})
	}
}

func TestAdoptionRelayKeepsClosingRecordsLocal(t *testing.T) {
	store := daemontest.OpenReplicaServiceStore(t)
	project, err := store.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	setupClosedAdoption(t, store, project)
	params := daemontest.RelayReplicaParams(t, store)
	params.ProjectName = project.Name
	params.AdoptExisting = true
	result, err := replica.EnsureFederationReplica(t.Context(), store, daemontest.NewReplicaCredentialStore(), nil, params)
	require.NoError(t, err)
	require.True(t, result.Adopted)
	closes, err := store.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: project.ID, Types: []string{"issue.closed"}, Limit: 100})
	require.NoError(t, err)
	require.Len(t, closes, 1)
	messages, err := store.EffectiveCloseMessages(t.Context(), project.ID, []string{*closes[0].IssueUID})
	require.NoError(t, err)
	require.Equal(t, "Fixed", messages[*closes[0].IssueUID])
	pending, err := store.PendingRelayDeliveries(t.Context(), params.Relay.BindingUID, db.RelayStreamEvent, 100)
	require.NoError(t, err)
	require.NotEmpty(t, pending)
	for _, envelope := range pending {
		require.Contains(t, string(envelope.Body), "issue.snapshot")
		require.NotContains(t, string(envelope.Body), "issue.close_history")
	}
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

func setupMappedAdoption(t *testing.T, store db.Storage, project db.Project) {
	t.Helper()
	ctx := t.Context()
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Imported", Author: "alice"})
	require.NoError(t, err)
	binding, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "github", SourceKey: "github:R", RemoteID: "R", DisplayName: "o/r", Config: []byte(`{}`), IntervalSeconds: 60})
	require.NoError(t, err)
	_, err = store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: project.ID, IssueID: &issue.ID, Source: binding.SourceKey, ExternalID: "I1", ObjectType: "issue"})
	require.NoError(t, err)
	_, err = store.DisableIssueSyncBindingByID(ctx, binding.ID)
	require.NoError(t, err)
}

func setupClosedAdoption(t *testing.T, store db.Storage, project db.Project) {
	t.Helper()
	ctx := t.Context()
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Completed", Author: "operator"})
	require.NoError(t, err)
	_, _, _, err = store.CloseIssue(ctx, issue.ID, "done", "operator", "Fixed", []db.Evidence{{Type: "commit", SHA: "abc1234"}})
	require.NoError(t, err)
}
