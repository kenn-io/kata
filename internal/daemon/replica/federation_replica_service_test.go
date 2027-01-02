package replica_test

import (
	"context"
	"errors"
	"net/url"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/replica"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/federationcoord"
)

// baseCredentialStore deliberately exposes only the public credential CRUD
// surface so capability-requirement tests do not accidentally inherit managed
// operations from replicaCredentialStore.
type baseCredentialStore struct {
	delegate *daemontest.ReplicaCredentialStore
}

func (s baseCredentialStore) FederationCredential(
	ctx context.Context, projectUID string,
) (config.FederationCredential, bool, error) {
	return s.delegate.FederationCredential(ctx, projectUID)
}

func (s baseCredentialStore) StoreFederationCredential(
	ctx context.Context, projectUID string, credential config.FederationCredential,
) error {
	return s.delegate.StoreFederationCredential(ctx, projectUID, credential)
}

func (s baseCredentialStore) DeleteFederationCredential(
	ctx context.Context, projectUID string,
) error {
	return s.delegate.DeleteFederationCredential(ctx, projectUID)
}

type leavePendingBarrierCredentialStore struct {
	config.FederationManagedCredentialStore
	leavePending chan struct{}
	pendingOnce  sync.Once
}

func newLeavePendingBarrierCredentialStore(store config.FederationManagedCredentialStore) *leavePendingBarrierCredentialStore {
	return &leavePendingBarrierCredentialStore{
		FederationManagedCredentialStore: store,
		leavePending:                     make(chan struct{}),
	}
}

func (s *leavePendingBarrierCredentialStore) ReplaceManagedFederationCredential(
	ctx context.Context,
	expected config.FederationManagedCredentialReservation,
	replacement config.FederationManagedCredentialReservation,
) error {
	err := s.FederationManagedCredentialStore.ReplaceManagedFederationCredential(
		ctx, expected, replacement,
	)
	if err == nil && replacement.Credential.LeavePending {
		s.pendingOnce.Do(func() { close(s.leavePending) })
	}
	return err
}

func TestEnsureFederationReplicaCreatesProjectBindingAndCredential(t *testing.T) {
	store := daemontest.OpenReplicaServiceStore(t)
	credentials := daemontest.NewReplicaCredentialStore()
	wakes := 0

	result, err := replica.EnsureFederationReplica(
		t.Context(), store, credentials, func() { wakes++ }, daemontest.ReplicaServiceParams(),
	)

	require.NoError(t, err)
	assert.Equal(t, "hub-project", result.Project.Name)
	assert.Equal(t, daemontest.ReplicaHubProjectUID, result.Project.UID)
	assert.Equal(t, db.FederationRoleSpoke, result.Binding.Role)
	assert.Equal(t, int64(42), result.Binding.HubProjectID)
	assert.Equal(t, daemontest.ReplicaHubProjectUID, result.Binding.HubProjectUID)
	assert.Equal(t, int64(9), result.Binding.ReplayHorizonEventID)
	assert.Equal(t, int64(8), result.Binding.PullCursorEventID)
	assert.True(t, result.Binding.PushEnabled)
	assert.False(t, result.Adopted)
	assert.Zero(t, result.AdoptionSnapshotCount)
	assert.Equal(t, 1, wakes)

	stored, ok, err := credentials.FederationCredential(t.Context(), result.Project.UID)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "pull,push", stored.Capabilities)
	assert.Equal(t, "enrollment-token", stored.Token)
	assert.False(t, stored.ManagedByConfig)
	assert.Empty(t, stored.HubCatalog)
	assert.Empty(t, stored.HubProjectName)
	assert.Empty(t, stored.RequestedActor)
	assert.Equal(t, 1, credentials.StoreCallCount())
}

func TestEnsureFederationReplicaPreservesHubURLPathPrefix(t *testing.T) {
	store := daemontest.OpenReplicaServiceStore(t)
	credentials := daemontest.NewReplicaCredentialStore()
	params := daemontest.ReplicaServiceParams()
	params.HubURL = "https://daemon.example/kata/hub/"
	params.Credential.HubURL = params.HubURL

	result, err := replica.EnsureFederationReplica(
		t.Context(), store, credentials, nil, params,
	)

	require.NoError(t, err)
	assert.Equal(t, "https://daemon.example/kata/hub", result.Binding.HubURL)
	stored, found, err := credentials.FederationCredential(
		t.Context(), result.Project.UID,
	)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "https://daemon.example/kata/hub", stored.HubURL)
}

func TestEnsureFederationReplicaPreservesEscapedHubURLPathPrefix(t *testing.T) {
	store := daemontest.OpenReplicaServiceStore(t)
	credentials := daemontest.NewReplicaCredentialStore()
	params := daemontest.ReplicaServiceParams()
	params.HubURL = "https://daemon.example/kata%2Fhub/"
	params.Credential.HubURL = params.HubURL

	result, err := replica.EnsureFederationReplica(
		t.Context(), store, credentials, nil, params,
	)

	require.NoError(t, err)
	assert.Equal(t, "https://daemon.example/kata%2Fhub", result.Binding.HubURL)
	stored, found, err := credentials.FederationCredential(
		t.Context(), result.Project.UID,
	)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "https://daemon.example/kata%2Fhub", stored.HubURL)

	downstreamURL, err := url.JoinPath(
		stored.HubURL,
		"/api/v1/federation/enrollments",
	)
	require.NoError(t, err)
	assert.Equal(
		t,
		"https://daemon.example/kata%2Fhub/api/v1/federation/enrollments",
		downstreamURL,
	)
}

func TestEnsureFederationReplicaRejectsUnsafeHubURLComponents(t *testing.T) {
	for _, tt := range []struct {
		name    string
		hubURL  string
		wantErr bool
		marker  string
	}{
		{
			name:    "user info",
			hubURL:  "https://planted-user@daemon.example/kata/hub",
			wantErr: true,
			marker:  "planted-user",
		},
		{
			name:    "query",
			hubURL:  "https://daemon.example/kata/hub?planted-query=1",
			wantErr: true,
			marker:  "planted-query",
		},
		{
			name:    "fragment",
			hubURL:  "https://daemon.example/kata/hub#planted-fragment",
			wantErr: true,
			marker:  "planted-fragment",
		},
		{
			name:    "empty query delimiter",
			hubURL:  "https://daemon.example/kata/hub?",
			wantErr: true,
			marker:  "?",
		},
		{
			name:    "empty fragment delimiter",
			hubURL:  "https://daemon.example/kata/hub#",
			wantErr: true,
			marker:  "#",
		},
		{
			name:   "clean path prefix",
			hubURL: "https://daemon.example/kata/hub/",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := daemontest.OpenReplicaServiceStore(t)
			credentials := daemontest.NewReplicaCredentialStore()
			params := daemontest.ReplicaServiceParams()
			params.HubURL = tt.hubURL
			params.Credential.HubURL = tt.hubURL

			result, err := replica.EnsureFederationReplica(
				t.Context(), store, credentials, nil, params,
			)

			if tt.wantErr {
				require.Error(t, err)
				assert.ErrorIs(t, err, replica.ErrFederationReplicaInvalidInput)
				assert.NotContains(t, err.Error(), tt.marker)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "https://daemon.example/kata/hub", result.Binding.HubURL)
		})
	}
}

func TestEnsureFederationReplicaRejectsMalformedHubOrigins(t *testing.T) {
	for _, tt := range []struct {
		name   string
		hubURL string
		marker string
	}{
		{
			name:   "empty hostname with port",
			hubURL: "https://:443/kata/hub",
			marker: ":443",
		},
		{
			name:   "invalid port",
			hubURL: "https://daemon.example:not-a-port/kata/hub",
			marker: "not-a-port",
		},
		{
			name:   "zero port",
			hubURL: "https://daemon.example:0/kata/hub",
			marker: ":0",
		},
		{
			name:   "out of range port",
			hubURL: "https://daemon.example:65536/kata/hub",
			marker: "65536",
		},
		{
			name:   "missing hostname",
			hubURL: "https:///kata/hub",
			marker: "kata/hub",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := daemontest.OpenReplicaServiceStore(t)
			credentials := daemontest.NewReplicaCredentialStore()
			params := daemontest.ReplicaServiceParams()
			params.HubURL = tt.hubURL
			params.Credential.HubURL = tt.hubURL

			_, err := replica.EnsureFederationReplica(
				t.Context(), store, credentials, nil, params,
			)

			require.Error(t, err)
			assert.ErrorIs(t, err, replica.ErrFederationReplicaInvalidInput)
			assert.NotContains(t, err.Error(), tt.marker)
			projects, listErr := store.ListProjects(t.Context())
			require.NoError(t, listErr)
			assert.Empty(t, projects)
			assert.Zero(t, credentials.StoreCallCount())
		})
	}
}

func TestLeaveFederationReplicaCredentialCleanupFailureResumesWithoutExtraWake(t *testing.T) {
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	credentials := daemontest.NewReplicaCredentialStore()
	created, err := replica.EnsureFederationReplica(
		ctx, store, credentials, nil, daemontest.ReplicaServiceParams(),
	)
	require.NoError(t, err)
	credentials.SetDeleteError(errors.New("credential cleanup unavailable"))
	wakes := 0

	_, err = replica.LeaveFederationReplica(
		ctx, store, credentials, func() { wakes++ }, created.Project.ID,
	)

	require.ErrorIs(t, err, replica.ErrFederationReplicaCredentialIO)
	assert.NotContains(t, err.Error(), "credential cleanup unavailable")
	_, bindingErr := store.FederationBindingByProject(ctx, created.Project.ID)
	assert.ErrorIs(t, bindingErr, db.ErrNotFound)
	_, found, credentialErr := credentials.FederationCredential(ctx, created.Project.UID)
	require.NoError(t, credentialErr)
	assert.True(t, found)
	assert.Equal(t, 1, credentials.DeleteCallCount())
	assert.Zero(t, wakes)

	credentials.SetDeleteError(nil)
	resumed, err := replica.LeaveFederationReplica(
		ctx, store, credentials, func() { wakes++ }, created.Project.ID,
	)

	require.NoError(t, err)
	assert.Empty(t, resumed.Role)
	_, found, credentialErr = credentials.FederationCredential(ctx, created.Project.UID)
	require.NoError(t, credentialErr)
	assert.False(t, found)
	assert.Equal(t, 2, credentials.DeleteCallCount())
	assert.Equal(t, 1, wakes)
}

func TestReserveFederationReplicaCredentialRequiresManagedStore(t *testing.T) {
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	project, err := store.CreateProjectWithUID(
		ctx, "spoke-project", daemontest.ReplicaLocalProjectUID,
	)
	require.NoError(t, err)
	delegate := daemontest.NewReplicaCredentialStore()
	credentials := baseCredentialStore{delegate: delegate}
	reservation := daemontest.ReplicaServiceParams().Credential
	reservation.ManagedByConfig = true
	reservation.SpokeProjectName = project.Name

	err = replica.ReserveFederationReplicaCredential(
		ctx, store, credentials,
		replica.ReserveFederationReplicaCredentialParams{
			HubProjectUID: daemontest.ReplicaHubProjectUID,
			ProjectName:   project.Name,
			Credential:    reservation,
		},
	)

	require.ErrorIs(t, err, replica.ErrFederationReplicaCredentialIO)
	_, found, readErr := credentials.FederationCredential(ctx, daemontest.ReplicaHubProjectUID)
	require.NoError(t, readErr)
	assert.False(t, found)
	_, bindingErr := store.FederationBindingByProject(ctx, project.ID)
	assert.ErrorIs(t, bindingErr, db.ErrNotFound)
}

func TestReserveFederationReplicaCredentialRejectsBindingThatAppearedAfterPreflight(t *testing.T) {
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	project, err := store.CreateProjectWithUID(
		ctx, "spoke-project", daemontest.ReplicaHubProjectUID,
	)
	require.NoError(t, err)
	params := daemontest.ReplicaServiceParams()
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               params.HubURL,
		HubProjectID:         params.HubProjectID,
		HubProjectUID:        params.HubProjectUID,
		ReplayHorizonEventID: params.ReplayHorizonEventID,
		Actor:                params.Credential.Actor,
		Enabled:              true,
	})
	require.NoError(t, err)
	credentials := daemontest.NewReplicaCredentialStore()
	reservation := params.Credential
	reservation.ManagedByConfig = true
	reservation.SpokeProjectName = project.Name

	err = replica.ReserveFederationReplicaCredential(
		ctx, store, credentials,
		replica.ReserveFederationReplicaCredentialParams{
			HubProjectUID: params.HubProjectUID,
			ProjectName:   project.Name,
			Credential:    reservation,
			ExpectedBound: false,
		},
	)

	require.ErrorIs(t, err, replica.ErrFederationReplicaBindingConflict)
	_, found, readErr := credentials.FederationCredential(ctx, params.HubProjectUID)
	require.NoError(t, readErr)
	assert.False(t, found)
}

// prepareLeaveFailureCredentialStore injects managed lookup and replacement
// failures into leave preparation, with hooks that observe suppression while
// each store call is in flight. FederationReplicaMappingSuppressed is a
// lock-free read, so the hooks see exactly what a concurrent reconciler sees.
type prepareLeaveFailureCredentialStore struct {
	*daemontest.ReplicaCredentialStore
	findErr    error
	managedErr error
	onFind     func()
	onReplace  func()
}

func (s *prepareLeaveFailureCredentialStore) FindManagedFederationCredential(
	ctx context.Context, projectName string,
) (config.FederationManagedCredentialReservation, bool, error) {
	if s.onFind != nil {
		s.onFind()
	}
	if s.findErr != nil {
		return config.FederationManagedCredentialReservation{}, false, s.findErr
	}
	return s.ReplicaCredentialStore.FindManagedFederationCredential(ctx, projectName)
}

func (s *prepareLeaveFailureCredentialStore) ReplaceManagedFederationCredential(
	ctx context.Context,
	expected config.FederationManagedCredentialReservation,
	replacement config.FederationManagedCredentialReservation,
) error {
	if s.onReplace != nil {
		s.onReplace()
	}
	if s.managedErr != nil {
		return s.managedErr
	}
	return s.ReplicaCredentialStore.ReplaceManagedFederationCredential(
		ctx, expected, replacement,
	)
}

func TestPrepareFederationReplicaLeaveFailurePublishesNoLeaveState(t *testing.T) {
	newBoundStore := func(t *testing.T) (
		*sqlitestore.Store, db.Project, *prepareLeaveFailureCredentialStore,
	) {
		t.Helper()
		store := daemontest.OpenReplicaServiceStore(t)
		project, err := store.CreateProjectWithUID(
			t.Context(), "spoke-project", daemontest.ReplicaLocalProjectUID,
		)
		require.NoError(t, err)
		credentials := &prepareLeaveFailureCredentialStore{
			ReplicaCredentialStore: daemontest.NewReplicaCredentialStore(),
		}
		reservation := daemontest.ReplicaServiceParams().Credential
		reservation.ManagedByConfig = true
		reservation.SpokeProjectName = project.Name
		require.NoError(t, credentials.ReserveManagedFederationCredential(
			t.Context(), config.FederationManagedCredentialReservation{
				ProjectUID: daemontest.ReplicaHubProjectUID,
				Credential: reservation,
			},
		))
		return store, project, credentials
	}

	t.Run("failed lookup never suppresses reconciliation", func(t *testing.T) {
		ctx := t.Context()
		store, project, credentials := newBoundStore(t)
		suppressedDuringFind := false
		credentials.onFind = func() {
			suppressedDuringFind = suppressedDuringFind ||
				replica.FederationReplicaMappingSuppressed(store, project.Name)
		}
		credentials.findErr = errors.New("injected lookup failure")

		_, err := replica.PrepareFederationReplicaLeave(ctx, store, credentials, project.ID, "")

		require.ErrorIs(t, err, replica.ErrFederationReplicaCredentialIO)
		assert.False(t, suppressedDuringFind,
			"suppression must not be observable before the durable leave mark succeeds")
		assert.False(t, replica.FederationReplicaMappingSuppressed(store, project.Name))
	})

	t.Run("failed durable mark never suppresses reconciliation", func(t *testing.T) {
		ctx := t.Context()
		store, project, credentials := newBoundStore(t)
		suppressedDuringReplace := false
		credentials.onReplace = func() {
			suppressedDuringReplace = suppressedDuringReplace ||
				replica.FederationReplicaMappingSuppressed(store, project.Name)
		}
		credentials.managedErr = errors.New("injected replacement failure")

		_, err := replica.PrepareFederationReplicaLeave(ctx, store, credentials, project.ID, "")

		require.ErrorIs(t, err, replica.ErrFederationReplicaCredentialIO)
		assert.False(t, suppressedDuringReplace,
			"suppression must not be observable before the durable leave mark succeeds")
		assert.False(t, replica.FederationReplicaMappingSuppressed(store, project.Name))
		current, found, readErr := credentials.FederationCredential(ctx, daemontest.ReplicaHubProjectUID)
		require.NoError(t, readErr)
		require.True(t, found)
		assert.False(t, current.LeavePending,
			"a failed replacement must leave the reservation unmarked")
	})

	t.Run("failed retry preserves a completed leave", func(t *testing.T) {
		ctx := t.Context()
		store, project, credentials := newBoundStore(t)
		_, err := replica.LeaveFederationReplica(ctx, store, credentials, nil, project.ID)
		require.NoError(t, err)
		require.True(t, replica.FederationReplicaMappingSuppressed(store, project.Name))
		credentials.findErr = errors.New("injected lookup failure")

		_, err = replica.PrepareFederationReplicaLeave(ctx, store, credentials, project.ID, "")

		require.ErrorIs(t, err, replica.ErrFederationReplicaCredentialIO)
		assert.True(t, replica.FederationReplicaMappingSuppressed(store, project.Name),
			"a failed leave retry must not erase the completed leave's suppression")
	})
}

func TestPrepareFederationReplicaLeaveDrainsAndBlocksHubOperations(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	store := daemontest.OpenReplicaServiceStore(t)
	project, err := store.CreateProjectWithUID(
		ctx, "spoke-project", daemontest.ReplicaLocalProjectUID,
	)
	require.NoError(t, err)
	credentials := daemontest.NewReplicaCredentialStore()
	reservation := daemontest.ReplicaServiceParams().Credential
	reservation.ManagedByConfig = true
	reservation.SpokeProjectName = project.Name
	baseline := config.FederationManagedCredentialReservation{
		ProjectUID: daemontest.ReplicaHubProjectUID,
		Credential: reservation,
	}
	require.NoError(t, credentials.ReserveManagedFederationCredential(ctx, baseline))
	endOperation, err := replica.BeginFederationReplicaHubOperation(
		ctx, store, credentials, project.Name, baseline,
	)
	require.NoError(t, err)
	prepared := make(chan replica.PrepareFederationReplicaLeaveResult, 1)
	prepareErr := make(chan error, 1)
	go func() {
		result, callErr := replica.PrepareFederationReplicaLeave(
			ctx, store, credentials, project.ID, "",
		)
		prepared <- result
		prepareErr <- callErr
	}()

	//nolint:kennlint // sleeptest: The leave marks the stored credential from another goroutine and sends no signal.
	require.Eventually(t, func() bool {
		current, found, readErr := credentials.FederationCredential(ctx, daemontest.ReplicaHubProjectUID)
		return readErr == nil && found && current.LeavePending
	}, time.Second, time.Millisecond)
	select {
	case <-prepared:
		require.FailNow(t, "prepare returned before the in-flight hub operation drained")
	default:
	}
	leavePending, finishErr := endOperation(ctx, 77)
	require.NoError(t, finishErr)
	assert.True(t, leavePending)
	var result replica.PrepareFederationReplicaLeaveResult
	select {
	case result = <-prepared:
	case <-ctx.Done():
		require.FailNow(t, "wait for prepared leave", "error: %v", ctx.Err())
	}
	require.NoError(t, <-prepareErr)
	require.True(t, result.ManagedReservationFound)
	assert.True(t, result.ManagedReservation.Credential.LeavePending)
	assert.Equal(t, int64(77), result.ManagedReservation.Credential.PendingEnrollmentID)

	_, err = replica.BeginFederationReplicaHubOperation(
		ctx, store, credentials, project.Name, result.ManagedReservation,
	)
	require.ErrorIs(t, err, replica.ErrFederationReplicaLeavePending)
}

func TestLeaveFederationReplicaRequiresManagedStoreForMarkedProject(t *testing.T) {
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	project, err := store.CreateProjectWithUID(
		ctx, "spoke-project", daemontest.ReplicaHubProjectUID,
	)
	require.NoError(t, err)
	binding, err := store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://hub.example",
		HubProjectID:         42,
		HubProjectUID:        daemontest.ReplicaHubProjectUID,
		ReplayHorizonEventID: 9,
		Enabled:              true,
	})
	require.NoError(t, err)
	delegate := daemontest.NewReplicaCredentialStore()
	reservation := daemontest.ReplicaServiceParams().Credential
	reservation.ManagedByConfig = true
	reservation.SpokeProjectName = project.Name
	delegate.Put(project.UID, reservation)
	credentials := baseCredentialStore{delegate: delegate}

	_, err = replica.LeaveFederationReplica(
		ctx, store, credentials, nil, project.ID,
	)

	require.ErrorIs(t, err, replica.ErrFederationReplicaCredentialIO)
	unchangedBinding, bindingErr := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, bindingErr)
	assert.Equal(t, binding, unchangedBinding)
	stored, found, readErr := credentials.FederationCredential(ctx, project.UID)
	require.NoError(t, readErr)
	require.True(t, found)
	assert.Equal(t, reservation, stored)
}

func TestLeaveFederationReplicaCleansExactManagedReservation(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	project, err := store.CreateProjectWithUID(
		ctx, "spoke-project", daemontest.ReplicaLocalProjectUID,
	)
	require.NoError(t, err)
	reservation := daemontest.ReplicaServiceParams().Credential
	reservation.ManagedByConfig = true
	reservation.SpokeProjectName = project.Name
	require.NoError(t, config.ReserveManagedFederationCredential(
		config.FederationManagedCredentialReservation{
			ProjectUID: daemontest.ReplicaHubProjectUID,
			Credential: reservation,
		},
	))
	wakes := 0

	_, err = replica.LeaveFederationReplica(
		ctx, store, config.DefaultFederationCredentialStore(),
		func() { wakes++ }, project.ID,
	)

	require.NoError(t, err)
	credentials, readErr := config.ReadFederationCredentials()
	require.NoError(t, readErr)
	assert.Empty(t, credentials.Projects)
	assert.Equal(t, 1, wakes)
}

func TestLeaveFederationReplicaRetainsConflictingManualCurrentUIDCredential(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	project, err := store.CreateProjectWithUID(
		ctx, "spoke-project", daemontest.ReplicaLocalProjectUID,
	)
	require.NoError(t, err)
	reservation := daemontest.ReplicaServiceParams().Credential
	reservation.Token = "pending-token-a"
	reservation.ManagedByConfig = true
	reservation.SpokeProjectName = project.Name
	require.NoError(t, config.WriteFederationCredential(
		daemontest.ReplicaHubProjectUID, reservation,
	))
	manual := daemontest.ReplicaServiceParams().Credential
	manual.Token = "manual-token-b"
	require.NoError(t, config.WriteFederationCredential(project.UID, manual))
	wakes := 0

	_, err = replica.LeaveFederationReplica(
		ctx, store, config.DefaultFederationCredentialStore(),
		func() { wakes++ }, project.ID,
	)

	require.NoError(t, err)
	credentials, readErr := config.ReadFederationCredentials()
	require.NoError(t, readErr)
	assert.Equal(t, manual, credentials.Projects[project.UID])
	assert.NotContains(t, credentials.Projects, daemontest.ReplicaHubProjectUID)
	assert.Equal(t, 1, wakes)
}

func TestLeaveFederationReplicaWakeRunsOutsideServiceLock(t *testing.T) {
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	credentials := daemontest.NewReplicaCredentialStore()
	created, err := replica.EnsureFederationReplica(
		ctx, store, credentials, nil, daemontest.ReplicaServiceParams(),
	)
	require.NoError(t, err)
	nestedDone := make(chan error, 1)
	leaveDone := make(chan error, 1)

	go func() {
		_, leaveErr := replica.LeaveFederationReplica(
			ctx, store, credentials, func() {
				_, nestedErr := replica.LeaveFederationReplica(
					ctx, store, credentials, nil, created.Project.ID,
				)
				nestedDone <- nestedErr
			}, created.Project.ID,
		)
		leaveDone <- leaveErr
	}()

	select {
	case err := <-nestedDone:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("wake callback deadlocked on the federation replica service lock")
	}
	select {
	case err := <-leaveDone:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("leave did not return after its wake callback")
	}
}

func TestEnsureFederationReplicaAdoptsStandaloneProjectWithSnapshot(t *testing.T) {
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	credentials := daemontest.NewReplicaCredentialStore()
	project, err := store.CreateProjectWithUID(ctx, "spoke-project", daemontest.ReplicaLocalProjectUID)
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "local issue",
		Author:    "local-author",
	})
	require.NoError(t, err)
	params := daemontest.ReplicaServiceParams()
	params.ProjectName = project.Name
	params.AdoptExisting = true
	wakes := 0

	result, err := replica.EnsureFederationReplica(ctx, store, credentials, func() { wakes++ }, params)

	require.NoError(t, err)
	assert.Equal(t, project.ID, result.Project.ID)
	assert.Equal(t, daemontest.ReplicaHubProjectUID, result.Project.UID)
	assert.True(t, result.Adopted)
	assert.Equal(t, int64(1), result.AdoptionSnapshotCount)
	assert.True(t, result.Binding.PushEnabled)
	assert.Equal(t, 1, wakes)
	events, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Limit: 10})
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, "issue.snapshot", events[0].Type)
	assert.Equal(t, "sync-agent", events[0].Actor)
}

func TestEnsureFederationReplicaRetainedProjectDoesNotSnapshotLocalComments(t *testing.T) {
	for _, restored := range []bool{false, true} {
		name := "archived"
		if restored {
			name = "restored"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			store := daemontest.OpenReplicaServiceStore(t)
			project, err := store.CreateProjectWithUID(ctx, "federation-01hznq7vfpk1xgd8r5mabcd4ex", daemontest.ReplicaHubProjectUID)
			require.NoError(t, err)
			issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "moved issue", Author: "worker"})
			require.NoError(t, err)
			_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "local edit"})
			require.NoError(t, err)
			_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: project.ID, Actor: "worker", Force: true})
			require.NoError(t, err)
			_, err = store.ExecContext(ctx, `INSERT INTO meta(key, value) VALUES(?, '1')`, db.FederationRetainedProjectPrefix+project.UID)
			require.NoError(t, err)
			params := daemontest.ReplicaServiceParams()
			params.AdoptExisting = true
			if restored {
				_, _, _, err = store.RestoreProject(ctx, project.ID, "worker")
				require.NoError(t, err)
			}
			credentials := daemontest.NewReplicaCredentialStore()
			result, err := replica.EnsureFederationReplica(ctx, store, credentials, nil, params)
			require.NoError(t, err)
			assert.Equal(t, project.ID, result.Project.ID)
			assert.Equal(t, params.ProjectName, result.Project.Name)
			assert.Nil(t, result.Project.DeletedAt)
			binding, err := store.FederationBindingByProject(ctx, project.ID)
			require.NoError(t, err)
			assert.Equal(t, daemontest.ReplicaHubProjectUID, binding.HubProjectUID)
			retained, err := store.IsFederationRetainedProject(ctx, project.UID)
			require.NoError(t, err)
			assert.False(t, retained)
			assert.Zero(t, result.AdoptionSnapshotCount)
			events, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Limit: 20})
			require.NoError(t, err)
			for _, event := range events {
				assert.NotEqual(t, "issue.snapshot", event.Type)
			}
		})
	}
}

func TestEnsureFederationReplicaRejectsDistinctCredentialAtAdoptionSource(t *testing.T) {
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	project, err := store.CreateProjectWithUID(ctx, "spoke-project", daemontest.ReplicaLocalProjectUID)
	require.NoError(t, err)
	credentials := daemontest.NewReplicaCredentialStore()
	source := daemontest.ReplicaServiceParams().Credential
	source.Token = "token-a"
	credentials.Put(project.UID, source)
	params := daemontest.ReplicaServiceParams()
	params.ProjectName = project.Name
	params.AdoptExisting = true
	params.Credential.Token = "token-b"
	wakes := 0

	_, err = replica.EnsureFederationReplica(
		ctx, store, credentials, func() { wakes++ }, params,
	)

	require.ErrorIs(t, err, replica.ErrFederationReplicaCredentialConflict)
	unchanged, projectErr := store.ProjectByID(ctx, project.ID)
	require.NoError(t, projectErr)
	assert.Equal(t, daemontest.ReplicaLocalProjectUID, unchanged.UID)
	_, bindingErr := store.FederationBindingByProject(ctx, project.ID)
	assert.ErrorIs(t, bindingErr, db.ErrNotFound)
	stored, ok, credentialErr := credentials.FederationCredential(ctx, project.UID)
	require.NoError(t, credentialErr)
	require.True(t, ok)
	assert.Equal(t, "token-a", stored.Token)
	_, ok, credentialErr = credentials.FederationCredential(ctx, daemontest.ReplicaHubProjectUID)
	require.NoError(t, credentialErr)
	assert.False(t, ok)
	assert.Zero(t, wakes)
}

func TestEnsureFederationReplicaRejectsManualAdoptionConflictingWithManagedReservation(t *testing.T) {
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	project, err := store.CreateProjectWithUID(ctx, "spoke-project", daemontest.ReplicaLocalProjectUID)
	require.NoError(t, err)
	delegate := daemontest.NewReplicaCredentialStore()
	reservation := daemontest.ReplicaServiceParams().Credential
	reservation.Token = "pending-token-a"
	reservation.ManagedByConfig = true
	reservation.SpokeProjectName = project.Name
	delegate.Put(daemontest.ReplicaHubProjectUID, reservation)
	credentials := delegate
	params := daemontest.ReplicaServiceParams()
	params.HubProjectID = 43
	params.HubProjectUID = "01HZNQ7VFPK1XGD8R5MABCD4EY"
	params.ProjectName = project.Name
	params.AdoptExisting = true
	params.Credential.HubProjectID = 43
	params.Credential.Token = "manual-token-b"
	wakes := 0

	_, err = replica.EnsureFederationReplica(
		ctx, store, credentials, func() { wakes++ }, params,
	)

	require.ErrorIs(t, err, replica.ErrFederationReplicaCredentialConflict)
	unchanged, projectErr := store.ProjectByID(ctx, project.ID)
	require.NoError(t, projectErr)
	assert.Equal(t, daemontest.ReplicaLocalProjectUID, unchanged.UID)
	_, bindingErr := store.FederationBindingByProject(ctx, project.ID)
	assert.ErrorIs(t, bindingErr, db.ErrNotFound)
	stored, found, credentialErr := credentials.FederationCredential(ctx, daemontest.ReplicaHubProjectUID)
	require.NoError(t, credentialErr)
	require.True(t, found)
	assert.Equal(t, reservation, stored)
	_, found, credentialErr = credentials.FederationCredential(ctx, params.HubProjectUID)
	require.NoError(t, credentialErr)
	assert.False(t, found)
	assert.Zero(t, wakes)
}

func TestEnsureFederationReplicaAcceptsManagedReservationAtCanonicalEndpoint(t *testing.T) {
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	delegate := daemontest.NewReplicaCredentialStore()
	reservation := daemontest.ReplicaServiceParams().Credential
	reservation.HubURL = "HTTP://HUB.EXAMPLE:00080/configured/base"
	reservation.ManagedByConfig = true
	reservation.SpokeProjectName = "hub-project"
	delegate.Put(daemontest.ReplicaHubProjectUID, reservation)
	credentials := delegate
	params := daemontest.ReplicaServiceParams()
	params.HubURL = "http://hub.example/configured/base/"
	params.Credential.HubURL = params.HubURL

	result, err := replica.EnsureFederationReplica(
		ctx, store, credentials, nil, params,
	)

	require.NoError(t, err)
	assert.Equal(t, "http://hub.example/configured/base", result.Binding.HubURL)
}

func TestEnsureFederationReplicaRejectsRemovedManagedReservation(t *testing.T) {
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	project, err := store.CreateProjectWithUID(
		ctx, "spoke-project", daemontest.ReplicaLocalProjectUID,
	)
	require.NoError(t, err)
	credentials := daemontest.NewReplicaCredentialStore()
	expected := daemontest.ReplicaServiceParams().Credential
	expected.Capabilities = "pull,push"
	expected.ManagedByConfig = true
	expected.SpokeProjectName = project.Name
	reservation := config.FederationManagedCredentialReservation{
		ProjectUID: daemontest.ReplicaHubProjectUID,
		Credential: expected,
	}
	require.NoError(t, credentials.ReserveManagedFederationCredential(ctx, reservation))
	require.NoError(t, credentials.DeleteManagedFederationCredential(ctx, reservation))
	params := daemontest.ReplicaServiceParams()
	params.ProjectName = project.Name
	params.AdoptExisting = true
	params.Credential = expected
	params.ManagedReservation = &replica.FederationReplicaManagedReservation{
		ProjectUID: daemontest.ReplicaHubProjectUID,
		Expected:   expected,
	}

	_, err = replica.EnsureFederationReplica(ctx, store, credentials, nil, params)

	require.ErrorIs(t, err, replica.ErrFederationReplicaReservationChanged)
	require.ErrorIs(t, err, replica.ErrFederationReplicaCredentialConflict)
	unchanged, projectErr := store.ProjectByID(ctx, project.ID)
	require.NoError(t, projectErr)
	assert.Equal(t, daemontest.ReplicaLocalProjectUID, unchanged.UID)
	_, bindingErr := store.FederationBindingByProject(ctx, project.ID)
	assert.ErrorIs(t, bindingErr, db.ErrNotFound)
	_, found, readErr := credentials.FederationCredential(ctx, daemontest.ReplicaHubProjectUID)
	require.NoError(t, readErr)
	assert.False(t, found)
	assert.Zero(t, credentials.StoreCallCount())
}

func TestEnsureFederationReplicaAcceptsUnchangedManagedReservation(t *testing.T) {
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	project, err := store.CreateProjectWithUID(
		ctx, "spoke-project", daemontest.ReplicaLocalProjectUID,
	)
	require.NoError(t, err)
	credentials := daemontest.NewReplicaCredentialStore()
	expected := daemontest.ReplicaServiceParams().Credential
	expected.Capabilities = "pull,push"
	expected.ManagedByConfig = true
	expected.SpokeProjectName = project.Name
	reservation := config.FederationManagedCredentialReservation{
		ProjectUID: daemontest.ReplicaHubProjectUID,
		Credential: expected,
	}
	require.NoError(t, credentials.ReserveManagedFederationCredential(ctx, reservation))
	params := daemontest.ReplicaServiceParams()
	params.ProjectName = project.Name
	params.AdoptExisting = true
	params.Credential = expected
	params.ManagedReservation = &replica.FederationReplicaManagedReservation{
		ProjectUID: daemontest.ReplicaHubProjectUID,
		Expected:   expected,
	}

	result, err := replica.EnsureFederationReplica(
		ctx, store, credentials, nil, params,
	)

	require.NoError(t, err)
	assert.True(t, result.Adopted)
	assert.Equal(t, project.ID, result.Project.ID)
	assert.Equal(t, daemontest.ReplicaHubProjectUID, result.Project.UID)
	assert.Equal(t, db.FederationRoleSpoke, result.Binding.Role)
	stored, found, readErr := credentials.FederationCredential(
		ctx, daemontest.ReplicaHubProjectUID,
	)
	require.NoError(t, readErr)
	require.True(t, found)
	assert.Equal(t, expected, stored)
}

func TestEnsureFederationReplicaRekeysCredentialBeforeAdoption(t *testing.T) {
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	project, err := store.CreateProjectWithUID(ctx, "spoke-project", daemontest.ReplicaLocalProjectUID)
	require.NoError(t, err)
	credentials := daemontest.NewReplicaCredentialStore()
	source := daemontest.ReplicaServiceParams().Credential
	source.Token = "token-a"
	credentials.Put(project.UID, source)
	replacement := source
	replacement.Actor = "identity-user"
	replacement.ManagedByConfig = true
	replacement.HubCatalog = "primary"
	replacement.HubProjectName = "hub-project"
	wantReplacement := replacement
	wantReplacement.Capabilities = "pull,push"
	params := daemontest.ReplicaServiceParams()
	params.ProjectName = project.Name
	params.AdoptExisting = true
	params.Credential = replacement
	params.CredentialRekey = &replica.FederationReplicaCredentialRekeySource{
		ProjectUID: project.UID,
		Expected:   source,
	}

	result, err := replica.EnsureFederationReplica(ctx, store, credentials, nil, params)

	require.NoError(t, err)
	assert.True(t, result.Adopted)
	assert.Equal(t, daemontest.ReplicaHubProjectUID, result.Project.UID)
	_, ok, credentialErr := credentials.FederationCredential(ctx, project.UID)
	require.NoError(t, credentialErr)
	assert.False(t, ok)
	stored, ok, credentialErr := credentials.FederationCredential(ctx, daemontest.ReplicaHubProjectUID)
	require.NoError(t, credentialErr)
	require.True(t, ok)
	assert.Equal(t, wantReplacement, stored)
	assert.Equal(t, 1, credentials.RekeyCalls)
}

func TestEnsureFederationReplicaValidatesBindingBeforeCredentialRekey(t *testing.T) {
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	project, err := store.CreateProjectWithUID(ctx, "spoke-project", daemontest.ReplicaLocalProjectUID)
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://other-hub.example",
		HubProjectID:         99,
		HubProjectUID:        "01HZNQ7VFPK1XGD8R5MABCD4EZ",
		ReplayHorizonEventID: 4,
		Enabled:              true,
	})
	require.NoError(t, err)
	credentials := daemontest.NewReplicaCredentialStore()
	source := daemontest.ReplicaServiceParams().Credential
	credentials.Put(project.UID, source)
	params := daemontest.ReplicaServiceParams()
	params.ProjectName = project.Name
	params.AdoptExisting = true
	params.CredentialRekey = &replica.FederationReplicaCredentialRekeySource{
		ProjectUID: project.UID,
		Expected:   source,
	}

	_, err = replica.EnsureFederationReplica(ctx, store, credentials, nil, params)

	require.ErrorIs(t, err, replica.ErrFederationReplicaBindingConflict)
	stored, found, readErr := credentials.FederationCredential(ctx, project.UID)
	require.NoError(t, readErr)
	require.True(t, found)
	assert.Equal(t, source, stored)
	_, found, readErr = credentials.FederationCredential(ctx, daemontest.ReplicaHubProjectUID)
	require.NoError(t, readErr)
	assert.False(t, found)
	assert.Zero(t, credentials.RekeyCalls)
}

func TestEnsureFederationReplicaClassifiesAtomicRekeyConflictWithoutMutation(t *testing.T) {
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	project, err := store.CreateProjectWithUID(ctx, "spoke-project", daemontest.ReplicaLocalProjectUID)
	require.NoError(t, err)
	credentials := daemontest.NewReplicaCredentialStore()
	source := daemontest.ReplicaServiceParams().Credential
	source.Token = "source-token"
	credentials.Put(project.UID, source)
	credentials.RekeyErr = config.ErrFederationCredentialConflict
	params := daemontest.ReplicaServiceParams()
	params.ProjectName = project.Name
	params.AdoptExisting = true
	params.Credential = source
	params.CredentialRekey = &replica.FederationReplicaCredentialRekeySource{
		ProjectUID: project.UID,
		Expected:   source,
	}
	wakes := 0

	_, err = replica.EnsureFederationReplica(
		ctx, store, credentials, func() { wakes++ }, params,
	)

	require.ErrorIs(t, err, replica.ErrFederationReplicaCredentialConflict)
	unchanged, projectErr := store.ProjectByID(ctx, project.ID)
	require.NoError(t, projectErr)
	assert.Equal(t, daemontest.ReplicaLocalProjectUID, unchanged.UID)
	_, bindingErr := store.FederationBindingByProject(ctx, project.ID)
	assert.ErrorIs(t, bindingErr, db.ErrNotFound)
	stored, found, credentialErr := credentials.FederationCredential(ctx, project.UID)
	require.NoError(t, credentialErr)
	require.True(t, found)
	assert.Equal(t, source, stored)
	_, found, credentialErr = credentials.FederationCredential(ctx, daemontest.ReplicaHubProjectUID)
	require.NoError(t, credentialErr)
	assert.False(t, found)
	assert.Equal(t, 1, credentials.RekeyCalls)
	assert.Zero(t, credentials.StoreCallCount())
	assert.Zero(t, wakes)
}

func TestEnsureFederationReplicaRejectsReplacementOfManagedTargetCredential(t *testing.T) {
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	credentials := daemontest.NewReplicaCredentialStore()
	managed := daemontest.ReplicaServiceParams().Credential
	managed.Token = "token-a"
	managed.ManagedByConfig = true
	managed.HubCatalog = "primary"
	managed.HubProjectName = "hub-project"
	credentials.Put(daemontest.ReplicaHubProjectUID, managed)
	params := daemontest.ReplicaServiceParams()
	params.Credential.Token = "token-b"
	wakes := 0

	_, err := replica.EnsureFederationReplica(
		ctx, store, credentials, func() { wakes++ }, params,
	)

	require.ErrorIs(t, err, replica.ErrFederationReplicaCredentialConflict)
	projects, listErr := store.ListProjects(ctx)
	require.NoError(t, listErr)
	assert.Empty(t, projects)
	stored, ok, credentialErr := credentials.FederationCredential(ctx, daemontest.ReplicaHubProjectUID)
	require.NoError(t, credentialErr)
	require.True(t, ok)
	assert.Equal(t, managed, stored)
	assert.Zero(t, wakes)
}

func TestEnsureFederationReplicaMatchingBindingIsIdempotentAcrossCanonicalEndpointSpellings(t *testing.T) {
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	credentials := daemontest.NewReplicaCredentialStore()
	wakes := 0
	first := daemontest.ReplicaServiceParams()
	first.HubURL = " HTTP://HUB.EXAMPLE:00080/proxy "
	first.Credential.HubURL = first.HubURL
	first.PushEnabled = false

	created, err := replica.EnsureFederationReplica(ctx, store, credentials, func() { wakes++ }, first)
	require.NoError(t, err)

	retry := first
	retry.HubURL = " http://hub.example/proxy/ "
	retry.Credential.HubURL = retry.HubURL
	retry.Credential.Token = "replacement-token"
	got, err := replica.EnsureFederationReplica(ctx, store, credentials, func() { wakes++ }, retry)

	require.NoError(t, err)
	assert.Equal(t, created.Project.ID, got.Project.ID)
	assert.Equal(t, int64(8), got.Binding.PullCursorEventID)
	assert.Equal(t, "http://hub.example/proxy", got.Binding.HubURL)
	assert.False(t, got.Adopted)
	assert.Equal(t, 2, wakes, "each successful ensure must wake exactly once")
	projects, err := store.ListProjects(ctx)
	require.NoError(t, err)
	assert.Len(t, projects, 1)
	stored, ok, err := credentials.FederationCredential(ctx, got.Project.UID)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "replacement-token", stored.Token)
	assert.Equal(t, "http://hub.example/proxy", stored.HubURL)
	persisted, err := store.FederationBindingByProject(ctx, got.Project.ID)
	require.NoError(t, err)
	assert.Equal(t, "http://hub.example/proxy", persisted.HubURL)

	downstreamURL, err := url.JoinPath(
		persisted.HubURL,
		"/api/v1/federation/enrollments",
	)
	require.NoError(t, err)
	assert.Equal(t, "http://hub.example/proxy/api/v1/federation/enrollments", downstreamURL)
}

func TestEnsureFederationReplicaWakeMayReenterAfterCompletedState(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := daemontest.OpenReplicaServiceStore(t)
	credentials := daemontest.NewReplicaCredentialStore()
	params := daemontest.ReplicaServiceParams()
	type ensureOutcome struct {
		result replica.EnsureFederationReplicaResult
		err    error
	}
	type completedState struct {
		project       db.Project
		projectErr    error
		binding       db.FederationBinding
		bindingErr    error
		credential    config.FederationCredential
		credentialOK  bool
		credentialErr error
	}
	callbackEntered := make(chan struct{})
	stateObserved := make(chan completedState, 1)
	innerDone := make(chan ensureOutcome, 1)
	outerDone := make(chan ensureOutcome, 1)
	var wakes atomic.Int64

	go func() {
		result, err := replica.EnsureFederationReplica(ctx, store, credentials, func() {
			wakes.Add(1)
			close(callbackEntered)
			state := completedState{}
			state.project, state.projectErr = store.ProjectByUID(ctx, params.HubProjectUID)
			if state.projectErr == nil {
				state.binding, state.bindingErr = store.FederationBindingByProject(ctx, state.project.ID)
				state.credential, state.credentialOK, state.credentialErr =
					credentials.FederationCredential(ctx, state.project.UID)
			}
			stateObserved <- state

			innerResult, innerErr := replica.EnsureFederationReplica(
				ctx, store, credentials, nil, params,
			)
			innerDone <- ensureOutcome{result: innerResult, err: innerErr}
		}, params)
		outerDone <- ensureOutcome{result: result, err: err}
	}()

	select {
	case <-callbackEntered:
	case <-ctx.Done():
		require.FailNow(t, "wait for wake callback entry", "error: %v", ctx.Err())
	}
	var state completedState
	select {
	case state = <-stateObserved:
	case <-ctx.Done():
		require.FailNow(t, "wait for completed state observation", "error: %v", ctx.Err())
	}
	require.NoError(t, state.projectErr)
	require.NoError(t, state.bindingErr)
	require.NoError(t, state.credentialErr)
	require.True(t, state.credentialOK)
	assert.Equal(t, params.HubProjectUID, state.project.UID)
	assert.Equal(t, params.HubURL, state.binding.HubURL)
	assert.Equal(t, params.HubProjectID, state.binding.HubProjectID)
	assert.True(t, state.binding.PushEnabled)
	assert.Equal(t, params.Credential.HubURL, state.credential.HubURL)
	assert.Equal(t, params.Credential.HubProjectID, state.credential.HubProjectID)
	assert.Equal(t, params.Credential.Token, state.credential.Token)

	var inner ensureOutcome
	select {
	case inner = <-innerDone:
	case <-ctx.Done():
		require.FailNow(t, "re-entrant ensure deadlocked in wake callback", "error: %v", ctx.Err())
	}
	require.NoError(t, inner.err)
	assert.Equal(t, state.project.ID, inner.result.Project.ID)
	assert.True(t, inner.result.Binding.PushEnabled)

	var outer ensureOutcome
	select {
	case outer = <-outerDone:
	case <-ctx.Done():
		require.FailNow(t, "outer ensure did not return after wake callback", "error: %v", ctx.Err())
	}
	require.NoError(t, outer.err)
	assert.Equal(t, state.project.ID, outer.result.Project.ID)
	assert.True(t, outer.result.Binding.PushEnabled)
	assert.Equal(t, int64(1), wakes.Load())
}

func TestEnsureFederationReplicaConcurrentDifferentHubJoinsStayConsistent(t *testing.T) {
	const repetitions = 24
	for repetition := range repetitions {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		store := daemontest.OpenReplicaServiceStore(t)
		project, err := store.CreateProjectWithUID(
			ctx, "hub-project", daemontest.ReplicaHubProjectUID,
		)
		require.NoError(t, err)
		credentials := daemontest.NewReplicaCredentialStore()
		first := daemontest.ReplicaServiceParams()
		first.PushEnabled = false
		first.Credential.Capabilities = "pull"
		first.HubURL = "https://hub-a.example/api"
		first.Credential.HubURL = first.HubURL
		first.Credential.Token = "token-a"
		second := first
		second.HubURL = "https://hub-b.example/api"
		second.HubProjectID = 73
		second.Credential.HubURL = second.HubURL
		second.Credential.HubProjectID = second.HubProjectID
		second.Credential.Token = "token-b"
		var wakes atomic.Int64
		type callResult struct {
			params replica.EnsureFederationReplicaParams
			result replica.EnsureFederationReplicaResult
			err    error
		}
		results := make(chan callResult, 2)
		start := make(chan struct{})
		for _, params := range []replica.EnsureFederationReplicaParams{first, second} {
			go func() {
				<-start
				result, callErr := replica.EnsureFederationReplica(
					ctx, store, credentials, func() { wakes.Add(1) }, params,
				)
				results <- callResult{params: params, result: result, err: callErr}
			}()
		}
		close(start)

		got := [2]callResult{}
		for i := range got {
			select {
			case got[i] = <-results:
			case <-ctx.Done():
				require.FailNow(
					t, "wait for concurrent ensure results",
					"repetition: %d, error: %v", repetition, ctx.Err(),
				)
			}
		}
		cancel()

		var winner *callResult
		failures := 0
		for i := range got {
			if got[i].err == nil {
				require.Nil(t, winner, "repetition %d", repetition)
				winner = &got[i]
				continue
			}
			failures++
			assert.ErrorIs(
				t, got[i].err, replica.ErrFederationReplicaBindingConflict,
				"repetition %d", repetition,
			)
		}
		require.NotNil(t, winner, "repetition %d", repetition)
		assert.Equal(t, 1, failures, "repetition %d", repetition)
		assert.Equal(t, int64(1), wakes.Load(), "repetition %d", repetition)

		binding, err := store.FederationBindingByProject(t.Context(), project.ID)
		require.NoError(t, err)
		stored, ok, err := credentials.FederationCredential(
			t.Context(), project.UID,
		)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, winner.params.HubURL, binding.HubURL)
		assert.Equal(t, winner.params.HubProjectID, binding.HubProjectID)
		assert.Equal(t, winner.params.HubProjectUID, binding.HubProjectUID)
		assert.Equal(t, winner.params.HubURL, stored.HubURL)
		assert.Equal(t, winner.params.HubProjectID, stored.HubProjectID)
		assert.Equal(t, winner.params.Credential.Token, stored.Token)
	}
}

func TestEnsureFederationReplicaRejectsPushCredentialBeforeBindingMutation(t *testing.T) {
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	credentials := daemontest.NewReplicaCredentialStore()
	var wakes int
	created, err := replica.EnsureFederationReplica(
		ctx, store, credentials, func() { wakes++ }, daemontest.ReplicaServiceParams(),
	)
	require.NoError(t, err)
	beforeBinding, err := store.FederationBindingByProject(ctx, created.Project.ID)
	require.NoError(t, err)
	beforeCredential, ok, err := credentials.FederationCredential(ctx, created.Project.UID)
	require.NoError(t, err)
	require.True(t, ok)
	beforeStoreCalls := credentials.StoreCallCount()
	wakes = 0
	invalid := daemontest.ReplicaServiceParams()
	invalid.HubURL = "HTTP://HUB.EXAMPLE:80/"
	invalid.Credential.HubURL = invalid.HubURL
	invalid.Credential.Token = "pull-only-token"
	invalid.Credential.Capabilities = "pull"
	invalid.Credential.AllowInsecure = false
	invalid.PushEnabled = false

	_, err = replica.EnsureFederationReplica(ctx, store, credentials, func() { wakes++ }, invalid)

	require.Error(t, err)
	assert.ErrorIs(t, err, replica.ErrFederationReplicaInvalidInput)
	afterBinding, bindErr := store.FederationBindingByProject(ctx, created.Project.ID)
	require.NoError(t, bindErr)
	assert.Equal(t, beforeBinding, afterBinding)
	afterCredential, ok, credentialErr := credentials.FederationCredential(ctx, created.Project.UID)
	require.NoError(t, credentialErr)
	require.True(t, ok)
	assert.Equal(t, beforeCredential, afterCredential)
	assert.Equal(t, beforeStoreCalls, credentials.StoreCallCount())
	assert.Zero(t, wakes)
}

func TestEnsureFederationReplicaCredentialReadFailureDoesNotMutate(t *testing.T) {
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	credentials := daemontest.NewReplicaCredentialStore()
	injected := errors.New("injected credential read failure")
	credentials.ReadErr = injected
	wakes := 0

	_, err := replica.EnsureFederationReplica(
		ctx, store, credentials, func() { wakes++ }, daemontest.ReplicaServiceParams(),
	)

	require.ErrorIs(t, err, replica.ErrFederationReplicaCredentialIO)
	assert.NotContains(t, err.Error(), injected.Error())
	projects, listErr := store.ListProjects(ctx)
	require.NoError(t, listErr)
	assert.Empty(t, projects)
	assert.Zero(t, credentials.StoreCallCount())
	assert.Zero(t, wakes)
}

func TestEnsureFederationReplicaCredentialWriteFailureRetriesBinding(t *testing.T) {
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	credentials := daemontest.NewReplicaCredentialStore()
	injected := errors.New("injected credential write failure")
	credentials.StoreErr = injected
	wakes := 0

	_, err := replica.EnsureFederationReplica(
		ctx, store, credentials, func() { wakes++ }, daemontest.ReplicaServiceParams(),
	)

	require.ErrorIs(t, err, replica.ErrFederationReplicaCredentialIO)
	assert.NotContains(t, err.Error(), injected.Error())
	project, projectErr := store.ProjectByUID(ctx, daemontest.ReplicaHubProjectUID)
	require.NoError(t, projectErr)
	binding, bindErr := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, bindErr)
	assert.False(t, binding.PushEnabled)
	_, ok, credentialErr := credentials.FederationCredential(ctx, project.UID)
	require.NoError(t, credentialErr)
	assert.False(t, ok)
	assert.Zero(t, wakes)

	credentials.StoreErr = nil
	result, err := replica.EnsureFederationReplica(
		ctx, store, credentials, func() { wakes++ }, daemontest.ReplicaServiceParams(),
	)

	require.NoError(t, err)
	assert.True(t, result.Binding.PushEnabled)
	_, ok, err = credentials.FederationCredential(ctx, project.UID)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, 1, wakes)
	projects, err := store.ListProjects(ctx)
	require.NoError(t, err)
	assert.Len(t, projects, 1)
}

func TestEnsureFederationReplicaDeliversCreatedEventBeforeCredentialWriteCompletes(t *testing.T) {
	store := daemontest.OpenReplicaServiceStore(t)
	credentials := daemontest.NewReplicaCredentialStoreBarrier()
	defer credentials.ReleaseStore()
	params := daemontest.ReplicaServiceParams()
	events := make(chan db.Event, 1)
	params.ProjectEventSink = func(event db.Event) { events <- event }
	type ensureResult struct {
		result replica.EnsureFederationReplicaResult
		err    error
	}
	resultCh := make(chan ensureResult, 1)
	go func() {
		result, err := replica.EnsureFederationReplica(t.Context(), store, credentials, nil, params)
		resultCh <- ensureResult{result: result, err: err}
	}()

	select {
	case <-credentials.StoreStarted:
	case <-time.After(time.Second):
		t.Fatal("credential write did not start")
	}
	select {
	case event := <-events:
		assert.Equal(t, "project.created", event.Type)
	case <-time.After(time.Second):
		t.Fatal("project event was not delivered before credential persistence")
	}

	credentials.ReleaseStore()
	result := <-resultCh
	require.NoError(t, result.err)
	assert.Equal(t, daemontest.ReplicaHubProjectUID, result.result.Project.UID)
}

func TestEnsureFederationReplicaCredentialWriteFailureRetriesAdoption(t *testing.T) {
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	credentials := daemontest.NewReplicaCredentialStore()
	project, err := store.CreateProjectWithUID(ctx, "spoke-project", daemontest.ReplicaLocalProjectUID)
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "local issue",
		Author:    "local-author",
	})
	require.NoError(t, err)
	params := daemontest.ReplicaServiceParams()
	params.ProjectName = project.Name
	params.AdoptExisting = true
	injected := errors.New("injected adoption credential write failure")
	credentials.StoreErr = injected
	wakes := 0

	_, err = replica.EnsureFederationReplica(ctx, store, credentials, func() { wakes++ }, params)

	require.ErrorIs(t, err, replica.ErrFederationReplicaCredentialIO)
	assert.NotContains(t, err.Error(), injected.Error())
	adopted, projectErr := store.ProjectByID(ctx, project.ID)
	require.NoError(t, projectErr)
	assert.Equal(t, daemontest.ReplicaHubProjectUID, adopted.UID)
	binding, bindErr := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, bindErr)
	assert.True(t, binding.PushEnabled, "push is part of the atomic adoption state")
	_, ok, credentialErr := credentials.FederationCredential(ctx, adopted.UID)
	require.NoError(t, credentialErr)
	assert.False(t, ok)
	events, eventErr := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Limit: 10})
	require.NoError(t, eventErr)
	require.Len(t, events, 1)
	assert.Zero(t, wakes)

	credentials.StoreErr = nil
	result, err := replica.EnsureFederationReplica(ctx, store, credentials, func() { wakes++ }, params)

	require.NoError(t, err)
	assert.False(t, result.Adopted)
	assert.Zero(t, result.AdoptionSnapshotCount)
	events, err = store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Limit: 10})
	require.NoError(t, err)
	assert.Len(t, events, 1)
	_, ok, err = credentials.FederationCredential(ctx, adopted.UID)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, 1, wakes)
}

func TestEnsureFederationReplicaPushEnableFailureRetriesWithoutDuplication(t *testing.T) {
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	credentials := daemontest.NewReplicaCredentialStore()
	_, err := store.ExecContext(ctx, `
		CREATE TRIGGER fail_federation_replica_push_enable
		BEFORE UPDATE OF push_enabled ON federation_bindings
		WHEN OLD.push_enabled = 0 AND NEW.push_enabled = 1
		BEGIN
			SELECT RAISE(FAIL, 'injected federation replica push failure');
		END`)
	require.NoError(t, err)
	wakes := 0

	failed, err := replica.EnsureFederationReplica(
		ctx, store, credentials, func() { wakes++ }, daemontest.ReplicaServiceParams(),
	)

	require.Error(t, err)
	assert.ErrorContains(t, err, "injected federation replica push failure")
	require.NotNil(t, failed.CreatedEvent)
	assert.Equal(t, "project.created", failed.CreatedEvent.Type)
	project, projectErr := store.ProjectByUID(ctx, daemontest.ReplicaHubProjectUID)
	require.NoError(t, projectErr)
	binding, bindErr := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, bindErr)
	assert.False(t, binding.PushEnabled)
	stored, ok, credentialErr := credentials.FederationCredential(ctx, project.UID)
	require.NoError(t, credentialErr)
	require.True(t, ok)
	assert.Equal(t, "enrollment-token", stored.Token)
	assert.Zero(t, wakes)
	_, err = store.ExecContext(ctx, `DROP TRIGGER fail_federation_replica_push_enable`)
	require.NoError(t, err)

	result, err := replica.EnsureFederationReplica(
		ctx, store, credentials, func() { wakes++ }, daemontest.ReplicaServiceParams(),
	)

	require.NoError(t, err)
	assert.True(t, result.Binding.PushEnabled)
	assert.Equal(t, 1, wakes)
	projects, err := store.ListProjects(ctx)
	require.NoError(t, err)
	assert.Len(t, projects, 1)
}

func TestEnsureFederationReplicaBindingFailurePreservesCreatedEvent(t *testing.T) {
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	credentials := daemontest.NewReplicaCredentialStore()
	_, err := store.ExecContext(ctx, `
		CREATE TRIGGER fail_federation_replica_binding
		BEFORE INSERT ON federation_bindings
		BEGIN
			SELECT RAISE(FAIL, 'injected federation replica binding failure');
		END`)
	require.NoError(t, err)

	failed, err := replica.EnsureFederationReplica(
		ctx, store, credentials, nil, daemontest.ReplicaServiceParams(),
	)

	require.ErrorContains(t, err, "injected federation replica binding failure")
	require.NotNil(t, failed.CreatedEvent)
	assert.Equal(t, "project.created", failed.CreatedEvent.Type)
	assert.Equal(t, daemontest.ReplicaHubProjectUID, failed.Project.UID)
}

func TestEnsureFederationReplicaRejectsBindingConflictsWithoutWaking(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*db.FederationBinding)
	}{
		{
			name: "different origin",
			mutate: func(binding *db.FederationBinding) {
				binding.HubURL = "https://other-hub.example"
			},
		},
		{
			name: "different path prefix",
			mutate: func(binding *db.FederationBinding) {
				binding.HubURL = "http://hub.example/alternate-prefix"
			},
		},
		{
			name: "different plaintext policy",
			mutate: func(binding *db.FederationBinding) {
				binding.AllowInsecure = true
			},
		},
		{
			name: "different hub project UID",
			mutate: func(binding *db.FederationBinding) {
				binding.HubProjectUID = daemontest.ReplicaLocalProjectUID
			},
		},
		{
			name: "different role",
			mutate: func(binding *db.FederationBinding) {
				binding.Role = db.FederationRoleHub
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			store := daemontest.OpenReplicaServiceStore(t)
			credentials := daemontest.NewReplicaCredentialStore()
			project, err := store.CreateProjectWithUID(ctx, "hub-project", daemontest.ReplicaHubProjectUID)
			require.NoError(t, err)
			binding := db.FederationBinding{
				ProjectID:            project.ID,
				Role:                 db.FederationRoleSpoke,
				HubURL:               "http://hub.example",
				HubProjectID:         42,
				HubProjectUID:        daemontest.ReplicaHubProjectUID,
				ReplayHorizonEventID: 9,
				PullCursorEventID:    8,
				Actor:                "sync-agent",
				Enabled:              true,
			}
			tt.mutate(&binding)
			persistedBefore, err := store.UpsertFederationBinding(ctx, binding)
			require.NoError(t, err)
			params := daemontest.ReplicaServiceParams()
			params.Credential.Token = ""
			storedBefore := daemontest.ReplicaServiceParams().Credential
			credentials.Put(daemontest.ReplicaHubProjectUID, storedBefore)
			wakes := 0

			_, err = replica.EnsureFederationReplica(ctx, store, credentials, func() { wakes++ }, params)

			require.Error(t, err)
			assert.ErrorIs(t, err, replica.ErrFederationReplicaBindingConflict)
			var serviceErr *replica.FederationReplicaError
			assert.ErrorAs(t, err, &serviceErr)
			assert.Zero(t, wakes)
			persistedAfter, bindingErr := store.FederationBindingByProject(ctx, project.ID)
			require.NoError(t, bindingErr)
			assert.Equal(t, persistedBefore, persistedAfter)
			storedAfter, found, credentialErr := credentials.FederationCredential(
				ctx, daemontest.ReplicaHubProjectUID,
			)
			require.NoError(t, credentialErr)
			require.True(t, found)
			assert.Equal(t, storedBefore, storedAfter)
		})
	}
}

func TestEnsureFederationReplicaZeroTokenRetryRejectsStaleStoredCredentialTarget(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		bindingURL           string
		bindingAllowInsecure bool
		storedURL            string
		storedAllowInsecure  bool
	}{
		{
			name:       "different path prefix",
			bindingURL: "http://hub.example/new-prefix",
			storedURL:  "http://hub.example/old-prefix",
		},
		{
			name:                 "different plaintext policy",
			bindingURL:           "http://hub.example",
			bindingAllowInsecure: true,
			storedURL:            "http://hub.example",
			storedAllowInsecure:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store := daemontest.OpenReplicaServiceStore(t)
			credentials := daemontest.NewReplicaCredentialStore()
			project, err := store.CreateProjectWithUID(ctx, "hub-project", daemontest.ReplicaHubProjectUID)
			require.NoError(t, err)
			bindingBefore, err := store.UpsertFederationBinding(ctx, db.FederationBinding{
				ProjectID:            project.ID,
				Role:                 db.FederationRoleSpoke,
				HubURL:               tc.bindingURL,
				HubProjectID:         42,
				HubProjectUID:        daemontest.ReplicaHubProjectUID,
				ReplayHorizonEventID: 9,
				PullCursorEventID:    8,
				Actor:                "sync-agent",
				AllowInsecure:        tc.bindingAllowInsecure,
				Enabled:              true,
			})
			require.NoError(t, err)
			credentialBefore := daemontest.ReplicaServiceParams().Credential
			credentialBefore.HubURL = tc.storedURL
			credentialBefore.AllowInsecure = tc.storedAllowInsecure
			credentials.Put(daemontest.ReplicaHubProjectUID, credentialBefore)
			params := daemontest.ReplicaServiceParams()
			params.HubURL = tc.bindingURL
			params.Credential.HubURL = tc.bindingURL
			params.Credential.AllowInsecure = tc.bindingAllowInsecure
			params.Credential.Token = ""
			wakes := 0

			_, err = replica.EnsureFederationReplica(
				ctx, store, credentials, func() { wakes++ }, params,
			)

			require.ErrorIs(t, err, replica.ErrFederationReplicaCredentialConflict)
			assert.Zero(t, wakes)
			bindingAfter, bindingErr := store.FederationBindingByProject(ctx, project.ID)
			require.NoError(t, bindingErr)
			assert.Equal(t, bindingBefore, bindingAfter)
			credentialAfter, found, credentialErr := credentials.FederationCredential(
				ctx, daemontest.ReplicaHubProjectUID,
			)
			require.NoError(t, credentialErr)
			require.True(t, found)
			assert.Equal(t, credentialBefore, credentialAfter)
		})
	}
}

func TestEnsureFederationReplicaRejectsMalformedStoredBindingOrigin(t *testing.T) {
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	credentials := daemontest.NewReplicaCredentialStore()
	project, err := store.CreateProjectWithUID(ctx, "hub-project", daemontest.ReplicaHubProjectUID)
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://hub.example",
		HubProjectID:         42,
		HubProjectUID:        daemontest.ReplicaHubProjectUID,
		ReplayHorizonEventID: 9,
		PullCursorEventID:    8,
		Actor:                "sync-agent",
		Enabled:              true,
	})
	require.NoError(t, err)
	_, err = store.ExecContext(
		ctx,
		`UPDATE federation_bindings SET hub_url = 'not-an-http-origin' WHERE project_id = ?`,
		project.ID,
	)
	require.NoError(t, err)
	params := daemontest.ReplicaServiceParams()
	params.Credential.Token = ""
	wakes := 0

	_, err = replica.EnsureFederationReplica(ctx, store, credentials, func() { wakes++ }, params)

	require.Error(t, err)
	assert.ErrorIs(t, err, replica.ErrFederationReplicaBindingConflict)
	binding, bindErr := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, bindErr)
	assert.Equal(t, "not-an-http-origin", binding.HubURL)
	assert.Zero(t, wakes)
}

func TestEnsureFederationReplicaDoesNotOverwriteConflictingCredential(t *testing.T) {
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	credentials := daemontest.NewReplicaCredentialStore()
	project, err := store.CreateProjectWithUID(ctx, "hub-project", daemontest.ReplicaHubProjectUID)
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://hub.example",
		HubProjectID:         42,
		HubProjectUID:        daemontest.ReplicaHubProjectUID,
		ReplayHorizonEventID: 9,
		PullCursorEventID:    8,
		Actor:                "sync-agent",
		Enabled:              true,
	})
	require.NoError(t, err)
	original := config.FederationCredential{
		HubURL:         "https://different-hub.example",
		HubProjectID:   73,
		Token:          "original-token",
		Capabilities:   "pull",
		Actor:          "manual-agent",
		HubProjectName: "other-project",
	}
	credentials.Credentials[project.UID] = original
	wakes := 0

	_, err = replica.EnsureFederationReplica(
		ctx, store, credentials, func() { wakes++ }, daemontest.ReplicaServiceParams(),
	)

	require.Error(t, err)
	assert.ErrorIs(t, err, replica.ErrFederationReplicaCredentialConflict)
	assert.Equal(t, original, credentials.Credentials[project.UID])
	assert.Zero(t, credentials.StoreCallCount())
	assert.Zero(t, wakes)
}

func TestEnsureFederationReplicaRejectsInvalidCanonicalOriginsBeforeMutation(t *testing.T) {
	t.Run("requested origin", func(t *testing.T) {
		ctx := t.Context()
		store := daemontest.OpenReplicaServiceStore(t)
		params := daemontest.ReplicaServiceParams()
		params.HubURL = "hub.example/no-scheme"
		params.Credential.HubURL = params.HubURL
		wakes := 0

		_, err := replica.EnsureFederationReplica(
			ctx, store, daemontest.NewReplicaCredentialStore(), func() { wakes++ }, params,
		)

		require.Error(t, err)
		assert.ErrorIs(t, err, replica.ErrFederationReplicaInvalidInput)
		projects, listErr := store.ListProjects(ctx)
		require.NoError(t, listErr)
		assert.Empty(t, projects)
		assert.Zero(t, wakes)
	})

	t.Run("stored credential origin", func(t *testing.T) {
		store := daemontest.OpenReplicaServiceStore(t)
		credentials := daemontest.NewReplicaCredentialStore()
		original := config.FederationCredential{
			HubURL:       "not-an-http-origin",
			HubProjectID: 42,
			Token:        "original-token",
		}
		credentials.Credentials[daemontest.ReplicaHubProjectUID] = original

		_, err := replica.EnsureFederationReplica(
			t.Context(), store, credentials, nil, daemontest.ReplicaServiceParams(),
		)

		require.Error(t, err)
		assert.ErrorIs(t, err, replica.ErrFederationReplicaCredentialConflict)
		assert.Equal(t, original, credentials.Credentials[daemontest.ReplicaHubProjectUID])
		assert.Zero(t, credentials.StoreCallCount())
	})
}

func TestEnsureFederationReplicaClearsLeaveStateAndRepermitsHubOperations(t *testing.T) {
	ctx := t.Context()
	store := daemontest.OpenReplicaServiceStore(t)
	params := daemontest.ReplicaServiceParams()
	project, err := store.CreateProjectWithUID(ctx, params.ProjectName, daemontest.ReplicaHubProjectUID)
	require.NoError(t, err)
	credentials := daemontest.NewReplicaCredentialStore()
	reservation := params.Credential
	reservation.ManagedByConfig = true
	reservation.SpokeProjectName = project.Name
	baseline := config.FederationManagedCredentialReservation{
		ProjectUID: daemontest.ReplicaHubProjectUID,
		Credential: reservation,
	}
	require.NoError(t, credentials.ReserveManagedFederationCredential(ctx, baseline))

	_, err = replica.LeaveFederationReplica(ctx, store, credentials, nil, project.ID)
	require.NoError(t, err)
	require.True(t, replica.FederationReplicaMappingSuppressed(store, project.Name),
		"a completed leave suppresses config-driven reconciliation")
	_, err = replica.BeginFederationReplicaHubOperation(
		ctx, store, credentials, project.Name, baseline,
	)
	require.ErrorIs(t, err, replica.ErrFederationReplicaLeavePending)
	assert.EqualError(t, err, "federation mapping was explicitly left")

	rejoined := params.Credential
	rejoined.ManagedByConfig = true
	rejoined.SpokeProjectName = project.Name
	rejoined.Capabilities = "pull,push"
	params.Credential = rejoined
	_, err = replica.EnsureFederationReplica(ctx, store, credentials, nil, params)
	require.NoError(t, err)

	assert.False(t, replica.FederationReplicaMappingSuppressed(store, project.Name),
		"a successful ensure re-permits reconciliation for the mapping")
	finish, err := replica.BeginFederationReplicaHubOperation(
		ctx, store, credentials, project.Name,
		config.FederationManagedCredentialReservation{
			ProjectUID: daemontest.ReplicaHubProjectUID, Credential: rejoined,
		},
	)
	require.NoError(t, err)
	leavePending, finishErr := finish(ctx, 0)
	require.NoError(t, finishErr)
	assert.False(t, leavePending)
}

func TestFederationReplicaHubOperationsRaceWithLeavePreparation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	store := daemontest.OpenReplicaServiceStore(t)
	project, err := store.CreateProjectWithUID(ctx, "spoke-project", daemontest.ReplicaLocalProjectUID)
	require.NoError(t, err)
	credentials := newLeavePendingBarrierCredentialStore(daemontest.NewReplicaCredentialStore())
	reservation := daemontest.ReplicaServiceParams().Credential
	reservation.ManagedByConfig = true
	reservation.SpokeProjectName = project.Name
	baseline := config.FederationManagedCredentialReservation{
		ProjectUID: daemontest.ReplicaHubProjectUID,
		Credential: reservation,
	}
	require.NoError(t, credentials.ReserveManagedFederationCredential(ctx, baseline))

	// Hold one operation open so leave preparation is guaranteed to reach its
	// drain wait while other operations are still registering and finishing.
	held, err := replica.BeginFederationReplicaHubOperation(
		ctx, store, credentials, project.Name, baseline,
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		// t.Context() is already canceled when cleanup runs.
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cleanupCancel()
		_, cleanupErr := held(cleanupCtx, 0)
		assert.NoError(t, cleanupErr)
	})

	const readerCount = 4
	readersReady := make(chan struct{}, readerCount)
	stopReader := make(chan struct{})
	readerDone := make(chan struct{}, readerCount)
	var stopReadersOnce sync.Once
	stopReaders := func() {
		stopReadersOnce.Do(func() { close(stopReader) })
	}
	t.Cleanup(func() {
		stopReaders()
		// t.Context() is already canceled when cleanup runs.
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cleanupCancel()
		for range readerCount {
			select {
			case <-readerDone:
			case <-cleanupCtx.Done():
				t.Errorf("wait for suppression reader cleanup: %v", cleanupCtx.Err())
				return
			}
		}
	})
	for range readerCount {
		go func() {
			defer func() { readerDone <- struct{}{} }()
			// Complete one real read before declaring this worker ready.
			_ = replica.FederationReplicaMappingSuppressed(store, project.Name)
			readersReady <- struct{}{}
			for {
				select {
				case <-stopReader:
					return
				default:
				}
				// The reconciler calls this without EnsureFederationReplicaMu.
				_ = replica.FederationReplicaMappingSuppressed(store, project.Name)
			}
		}()
	}
	for range readerCount {
		select {
		case <-readersReady:
		case <-ctx.Done():
			t.Fatalf("wait for suppression reader readiness: %v", ctx.Err())
		}
	}

	type hubOperationResult struct {
		beginErr  error
		finishErr error
	}
	const churnCount = 8
	churnResults := make(chan hubOperationResult, churnCount)
	for range churnCount {
		go func() {
			finish, beginErr := replica.BeginFederationReplicaHubOperation(
				ctx, store, credentials, project.Name, baseline,
			)
			if beginErr != nil {
				churnResults <- hubOperationResult{beginErr: beginErr}
				return
			}
			_, finishErr := finish(ctx, 0)
			churnResults <- hubOperationResult{finishErr: finishErr}
		}()
	}

	type prepareResult struct {
		result replica.PrepareFederationReplicaLeaveResult
		err    error
	}
	prepared := make(chan prepareResult, 1)
	go func() {
		result, prepareErr := replica.PrepareFederationReplicaLeave(
			ctx, store, credentials, project.ID, "",
		)
		prepared <- prepareResult{result: result, err: prepareErr}
	}()

	select {
	case <-credentials.leavePending:
	case <-ctx.Done():
		t.Fatalf("wait for durable leave-pending marker: %v", ctx.Err())
	}

	// The held operation keeps preparation in its drain wait. Without that
	// wait, the prepared result becomes observable before this timer fires.
	select {
	case call := <-prepared:
		t.Fatalf("prepare returned before the held hub operation drained: %v", call.err)
	case <-time.After(100 * time.Millisecond): //nolint:kennlint // deadlinetest: absence window; the held hub operation keeps preparation in its drain wait
	}

	for range churnCount {
		select {
		case result := <-churnResults:
			if result.beginErr != nil {
				assert.ErrorIs(t, result.beginErr, replica.ErrFederationReplicaLeavePending)
			}
			assert.NoError(t, result.finishErr)
		case <-ctx.Done():
			t.Fatalf("wait for hub-operation churn: %v", ctx.Err())
		}
	}

	_, finishErr := held(ctx, 91)
	require.NoError(t, finishErr)

	var call prepareResult
	select {
	case call = <-prepared:
	case <-ctx.Done():
		t.Fatalf("leave preparation never drained: %v", ctx.Err())
	}
	require.NoError(t, call.err)
	require.True(t, call.result.ManagedReservationFound)
	assert.True(t, call.result.ManagedReservation.Credential.LeavePending)
	assert.Equal(t, int64(91), call.result.ManagedReservation.Credential.PendingEnrollmentID)
	stopReaders()

	assert.True(t, replica.FederationReplicaMappingSuppressed(store, project.Name))
	_, err = replica.BeginFederationReplicaHubOperation(
		ctx, store, credentials, project.Name, baseline,
	)
	require.ErrorIs(t, err, replica.ErrFederationReplicaLeavePending)
}

func TestRecordFederationReplicaPendingEnrollment(t *testing.T) {
	ctx := t.Context()
	newLeavePreparedStore := func(t *testing.T) (*sqlitestore.Store, *daemontest.ReplicaCredentialStore, db.Project) {
		t.Helper()
		store := daemontest.OpenReplicaServiceStore(t)
		project, err := store.CreateProjectWithUID(
			ctx, "spoke-project", daemontest.ReplicaLocalProjectUID,
		)
		require.NoError(t, err)
		credentials := daemontest.NewReplicaCredentialStore()
		reservation := daemontest.ReplicaServiceParams().Credential
		reservation.ManagedByConfig = true
		reservation.SpokeProjectName = project.Name
		require.NoError(t, credentials.ReserveManagedFederationCredential(
			ctx,
			config.FederationManagedCredentialReservation{
				ProjectUID: daemontest.ReplicaHubProjectUID, Credential: reservation,
			},
		))
		return store, credentials, project
	}

	t.Run("stamps a prepared leave", func(t *testing.T) {
		store, credentials, project := newLeavePreparedStore(t)
		_, err := replica.PrepareFederationReplicaLeave(ctx, store, credentials, project.ID, "")
		require.NoError(t, err)

		pendingFound, err := replica.RecordFederationReplicaPendingEnrollment(
			ctx, credentials, project.Name, 71,
		)
		require.NoError(t, err)
		assert.True(t, pendingFound)
		stamped, found, err := credentials.FederationCredential(ctx, daemontest.ReplicaHubProjectUID)
		require.NoError(t, err)
		require.True(t, found)
		assert.True(t, stamped.LeavePending)
		assert.Equal(t, int64(71), stamped.PendingEnrollmentID)
	})

	t.Run("restamping the same enrollment does not rewrite", func(t *testing.T) {
		store, credentials, project := newLeavePreparedStore(t)
		_, err := replica.PrepareFederationReplicaLeave(ctx, store, credentials, project.ID, "")
		require.NoError(t, err)
		_, err = replica.RecordFederationReplicaPendingEnrollment(
			ctx, credentials, project.Name, 71,
		)
		require.NoError(t, err)
		writes := credentials.ManagedReplaces()

		pendingFound, err := replica.RecordFederationReplicaPendingEnrollment(
			ctx, credentials, project.Name, 71,
		)
		require.NoError(t, err)
		assert.True(t, pendingFound)
		assert.Equal(t, writes, credentials.ManagedReplaces(),
			"an unchanged stamp must not rewrite the credential store")
	})

	t.Run("never stamps a reservation that is not leaving", func(t *testing.T) {
		_, credentials, project := newLeavePreparedStore(t)

		pendingFound, err := replica.RecordFederationReplicaPendingEnrollment(
			ctx, credentials, project.Name, 71,
		)
		require.NoError(t, err)
		assert.False(t, pendingFound)
		assert.Zero(t, credentials.ManagedReplaces())
		current, found, err := credentials.FederationCredential(ctx, daemontest.ReplicaHubProjectUID)
		require.NoError(t, err)
		require.True(t, found)
		assert.False(t, current.LeavePending)
		assert.Zero(t, current.PendingEnrollmentID,
			"a pending enrollment without a pending leave is a rejected credential state")
	})
}

var _ config.FederationCredentialStore = (*daemontest.ReplicaCredentialStore)(nil)
var _ config.FederationManagedCredentialStore = (*daemontest.ReplicaCredentialStore)(nil)
var _ config.FederationCredentialReplacer = (*daemontest.ReplicaCredentialStore)(nil)
var _ config.FederationCredentialStore = baseCredentialStore{}

func TestEnsureFederationReplicaReplacesOnlyTheNamedBoundActor(t *testing.T) {
	store := daemontest.OpenReplicaServiceStore(t)
	credentials := daemontest.NewReplicaCredentialStore()
	first := daemontest.ReplicaServiceParams()
	first.PushEnabled = false
	result, err := replica.EnsureFederationReplica(t.Context(), store, credentials, nil, first)
	require.NoError(t, err)
	saved, ok, err := credentials.FederationCredential(t.Context(), result.Project.UID)
	require.NoError(t, err)
	require.True(t, ok)

	second := daemontest.ReplicaServiceParams()
	second.Credential.Actor = "sync-agent-renewed"
	second.ExpectedCredential = &saved
	for _, replaces := range []string{"", "someone-else"} {
		second.ReplacesBoundActor = replaces
		_, err = replica.EnsureFederationReplica(t.Context(), store, credentials, nil, second)
		require.ErrorIs(t, err, replica.ErrFederationReplicaBindingConflict, "replacing %q must not move the bound actor", replaces)
		binding, err := store.FederationBindingByProject(t.Context(), result.Project.ID)
		require.NoError(t, err)
		assert.Equal(t, "sync-agent", binding.Actor)
		assert.False(t, binding.PushEnabled)
	}

	second.ReplacesBoundActor = "sync-agent"
	replaced, err := replica.EnsureFederationReplica(t.Context(), store, credentials, nil, second)
	require.NoError(t, err)
	assert.Equal(t, "sync-agent-renewed", replaced.Binding.Actor)
	assert.True(t, replaced.Binding.PushEnabled)
	stored, ok, err := credentials.FederationCredential(t.Context(), result.Project.UID)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "sync-agent-renewed", stored.Actor)
}

// A sync turn reads the binding once. One that started while the replica was
// read-only would reset the project without checking for local changes, so
// turning writes on waits for running syncs to finish. That holds for a new
// approval naming a new actor, and for an approval reused after a downgrade
// turned push off and then failed to release it.
func TestEnsureFederationReplicaPushChangeWaitsForRunningSync(t *testing.T) {
	for _, tc := range []struct {
		name, actor, replaces string
	}{
		{name: "new approval with new actor", actor: "sync-agent-renewed", replaces: "sync-agent"},
		{name: "reused approval", actor: "sync-agent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkPushChangeWaitsForRunningSync(t, tc.actor, tc.replaces)
		})
	}
}

func checkPushChangeWaitsForRunningSync(t *testing.T, actor, replaces string) {
	t.Helper()
	store := daemontest.OpenReplicaServiceStore(t)
	credentials := daemontest.NewReplicaCredentialStore()
	first := daemontest.ReplicaServiceParams()
	first.PushEnabled = false
	result, err := replica.EnsureFederationReplica(t.Context(), store, credentials, nil, first)
	require.NoError(t, err)
	saved, ok, err := credentials.FederationCredential(t.Context(), result.Project.UID)
	require.NoError(t, err)
	require.True(t, ok)

	key := federationcoord.Key(store.InstanceUID(), result.Project.ID)
	finishSync, err := federationcoord.BeginSync(t.Context(), key, store, result.Project.ID)
	require.NoError(t, err)
	syncFinished := false
	defer func() {
		if !syncFinished {
			finishSync()
		}
	}()
	second := daemontest.ReplicaServiceParams()
	second.Credential.Actor = actor
	second.ExpectedCredential = &saved
	second.ReplacesBoundActor = replaces
	type outcome struct {
		result replica.EnsureFederationReplicaResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		upgraded, err := replica.EnsureFederationReplica(t.Context(), store, credentials, nil, second)
		done <- outcome{upgraded, err}
	}()
	// A waiting drain makes new transport admission report busy.
	for {
		select {
		case got := <-done:
			require.Failf(t, "turning push on did not wait for the running sync", "push enabled %v, err %v", got.result.Binding.PushEnabled, got.err)
		default:
		}
		release, err := federationcoord.TryBeginSync(t.Context(), key, store, result.Project.ID)
		if errors.Is(err, federationcoord.ErrBusy) {
			break
		}
		require.NoError(t, err)
		release()
		runtime.Gosched()
	}
	binding, err := store.FederationBindingByProject(t.Context(), result.Project.ID)
	require.NoError(t, err)
	assert.False(t, binding.PushEnabled, "writes stay off while the read-only sync runs")
	assert.Equal(t, "sync-agent", binding.Actor)

	syncFinished = true
	finishSync()
	got := <-done
	require.NoError(t, got.err)
	assert.True(t, got.result.Binding.PushEnabled)
	assert.Equal(t, actor, got.result.Binding.Actor)
}

// A sync that is pushing when push turns off finishes first, so no edits are
// sent after the join reports that push is off. That holds even when push looks
// off already, because another join can turn it on before this one finishes.
func TestEnsureFederationReplicaPushOffWaitsForRunningSync(t *testing.T) {
	for _, name := range []string{"same project name", "other project name", "push already off"} {
		t.Run(name, func(t *testing.T) {
			store := daemontest.OpenReplicaServiceStore(t)
			credentials := daemontest.NewReplicaCredentialStore()
			params := daemontest.ReplicaServiceParams()
			params.PushEnabled = name != "push already off"
			result, err := replica.EnsureFederationReplica(t.Context(), store, credentials, nil, params)
			require.NoError(t, err)
			require.Equal(t, params.PushEnabled, result.Binding.PushEnabled)
			key := federationcoord.Key(store.InstanceUID(), result.Project.ID)
			finishSync, err := federationcoord.BeginSync(t.Context(), key, store, result.Project.ID)
			require.NoError(t, err)
			finishSync = sync.OnceFunc(finishSync)
			defer finishSync()
			_, err = replica.EnsureFederationReplica(t.Context(), store, credentials, nil, params)
			require.NoError(t, err, "a join that changes nothing does not wait")
			if name == "other project name" {
				params.ProjectName = "another-name"
			}
			params.PushEnabled, params.StopPush = false, true
			type outcome struct {
				result replica.EnsureFederationReplicaResult
				err    error
			}
			done := make(chan outcome, 1)
			go func() {
				stopped, err := replica.EnsureFederationReplica(t.Context(), store, credentials, nil, params)
				done <- outcome{stopped, err}
			}()
			// A waiting drain makes new transport admission report busy.
			for {
				select {
				case got := <-done:
					require.Failf(t, "turning push off did not wait for the running sync", "err %v", got.err)
				default:
				}
				release, err := federationcoord.TryBeginSync(t.Context(), key, store, result.Project.ID)
				if errors.Is(err, federationcoord.ErrBusy) {
					break
				}
				require.NoError(t, err)
				release()
				runtime.Gosched()
			}
			finishSync()
			got := <-done
			require.NoError(t, got.err)
			assert.Equal(t, result.Binding.PushEnabled, got.result.PushTurnedOff)
			assert.False(t, got.result.Binding.PushEnabled)
		})
	}
}

// stopBeforeRefreshStore turns push off after the join read the binding, as a
// second daemon on the same database can.
type stopBeforeRefreshStore struct {
	db.Storage
}

func (s stopBeforeRefreshStore) RefreshFederationBinding(ctx context.Context, b db.FederationBinding, stopPush bool) (db.FederationBinding, error) {
	if _, err := s.Storage.RefreshFederationBinding(ctx, b, true); err != nil {
		return db.FederationBinding{}, err
	}
	return s.Storage.RefreshFederationBinding(ctx, b, stopPush)
}

func TestEnsureFederationReplicaRefreshKeepsConcurrentStop(t *testing.T) {
	store := daemontest.OpenReplicaServiceStore(t)
	credentials := daemontest.NewReplicaCredentialStore()
	params := daemontest.ReplicaServiceParams()
	params.PushEnabled = true
	joined, err := replica.EnsureFederationReplica(t.Context(), store, credentials, nil, params)
	require.NoError(t, err)
	require.True(t, joined.Binding.PushEnabled)

	// The caller asked for push, so it must hear that push is off.
	_, err = replica.EnsureFederationReplica(t.Context(), stopBeforeRefreshStore{store}, credentials, nil, params)
	require.ErrorIs(t, err, replica.ErrFederationReplicaBindingConflict)
	binding, err := store.FederationBindingByProject(t.Context(), joined.Project.ID)
	require.NoError(t, err)
	assert.False(t, binding.PushEnabled)
}
