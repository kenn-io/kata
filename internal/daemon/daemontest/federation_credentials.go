package daemontest

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/replica"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/testfix"
)

// The project UIDs that replica service tests use on the hub and locally.
const (
	ReplicaHubProjectUID   = "01HZNQ7VFPK1XGD8R5MABCD4EX"
	ReplicaLocalProjectUID = "01HZNQ7VFPK1XGD8R5MABCD4EA"
)

// ReplicaCredentialStore is an in-memory federation credential store that counts
// calls and returns injected errors. Mu guards every field.
type ReplicaCredentialStore struct {
	Mu                  sync.Mutex
	Credentials         map[string]config.FederationCredential
	ReadErr             error
	StoreErr            error
	deleteErr           error
	RekeyErr            error
	ReplaceErr          error
	ReadCalls           int
	ListCalls           int
	StoreCalls          int
	deleteCalls         int
	RekeyCalls          int
	ReplaceCalls        int
	managedReplaceCalls int
}

// NewReplicaCredentialStore returns an empty store.
func NewReplicaCredentialStore() *ReplicaCredentialStore {
	return &ReplicaCredentialStore{Credentials: make(map[string]config.FederationCredential)}
}

// FederationCredential returns the credential for projectUID.
func (s *ReplicaCredentialStore) FederationCredential(
	_ context.Context, projectUID string,
) (config.FederationCredential, bool, error) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.ReadCalls++
	if s.ReadErr != nil {
		return config.FederationCredential{}, false, s.ReadErr
	}
	credential, ok := s.Credentials[projectUID]
	return credential, ok, nil
}

// PendingRelayCredentialMetadata returns the one pending relay enrollment for
// projectName.
func (s *ReplicaCredentialStore) PendingRelayCredentialMetadata(
	_ context.Context,
	projectName string,
) (string, config.FederationCredentialMetadata, bool, error) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	var projectUID string
	var metadata config.FederationCredentialMetadata
	for uid, credential := range s.Credentials {
		if !credential.RelayEnrollmentPending || credential.SpokeProjectName != projectName {
			continue
		}
		if projectUID != "" {
			return "", config.FederationCredentialMetadata{}, false, config.ErrFederationCredentialConflict
		}
		projectUID = uid
		metadata = credential.Metadata()
	}
	return projectUID, metadata, projectUID != "", nil
}

// StoreFederationCredential stores the credential for projectUID.
func (s *ReplicaCredentialStore) StoreFederationCredential(
	_ context.Context, projectUID string, credential config.FederationCredential,
) error {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.StoreCalls++
	if s.StoreErr != nil {
		return s.StoreErr
	}
	s.Credentials[projectUID] = credential
	return nil
}

// DeleteFederationCredential removes the credential for projectUID.
func (s *ReplicaCredentialStore) DeleteFederationCredential(_ context.Context, projectUID string) error {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.deleteCalls++
	if s.deleteErr != nil {
		return s.deleteErr
	}
	delete(s.Credentials, projectUID)
	return nil
}

// RekeyFederationCredential moves a credential to another project UID.
func (s *ReplicaCredentialStore) RekeyFederationCredential(
	_ context.Context, rekey config.FederationCredentialRekey,
) error {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.RekeyCalls++
	if s.RekeyErr != nil {
		return s.RekeyErr
	}
	source, sourceFound := s.Credentials[rekey.FromProjectUID]
	target, targetFound := s.Credentials[rekey.ToProjectUID]
	if !sourceFound {
		if targetFound && target == rekey.Replacement {
			return nil
		}
		return config.ErrFederationCredentialConflict
	}
	if source != rekey.Expected ||
		(targetFound && target != rekey.Expected && target != rekey.Replacement) {
		return config.ErrFederationCredentialConflict
	}
	s.Credentials[rekey.ToProjectUID] = rekey.Replacement
	delete(s.Credentials, rekey.FromProjectUID)
	return nil
}

// ReserveManagedFederationCredential stores a config-managed credential.
func (s *ReplicaCredentialStore) ReserveManagedFederationCredential(
	_ context.Context, reservation config.FederationManagedCredentialReservation,
) error {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	if existing, found := s.Credentials[reservation.ProjectUID]; found &&
		existing != reservation.Credential {
		return config.ErrFederationCredentialConflict
	}
	s.Credentials[reservation.ProjectUID] = reservation.Credential
	return nil
}

// FindManagedFederationCredential returns the matching config-managed credential.
func (s *ReplicaCredentialStore) FindManagedFederationCredential(
	_ context.Context, projectName string,
) (config.FederationManagedCredentialReservation, bool, error) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	var match config.FederationManagedCredentialReservation
	found := false
	for projectUID, credential := range s.Credentials {
		if !credential.ManagedByConfig || credential.SpokeProjectName != projectName {
			continue
		}
		if found {
			return config.FederationManagedCredentialReservation{}, false,
				config.ErrFederationCredentialConflict
		}
		match = config.FederationManagedCredentialReservation{
			ProjectUID: projectUID,
			Credential: credential,
		}
		found = true
	}
	return match, found, nil
}

// ListManagedFederationCredentials returns every config-managed credential.
func (s *ReplicaCredentialStore) ListManagedFederationCredentials(_ context.Context) ([]config.FederationManagedCredentialReservation, error) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.ListCalls++
	var result []config.FederationManagedCredentialReservation
	for uid, credential := range s.Credentials {
		if credential.ManagedByConfig {
			result = append(result, config.FederationManagedCredentialReservation{ProjectUID: uid, Credential: credential})
		}
	}
	return result, nil
}

// DeleteManagedFederationCredential removes a config-managed credential.
func (s *ReplicaCredentialStore) DeleteManagedFederationCredential(
	_ context.Context, reservation config.FederationManagedCredentialReservation,
) error {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	current, found := s.Credentials[reservation.ProjectUID]
	if !found {
		return nil
	}
	if current != reservation.Credential || !current.ManagedByConfig {
		return config.ErrFederationCredentialConflict
	}
	delete(s.Credentials, reservation.ProjectUID)
	return nil
}

// ReplaceManagedFederationCredential replaces a config-managed credential.
func (s *ReplicaCredentialStore) ReplaceManagedFederationCredential(
	_ context.Context,
	expected config.FederationManagedCredentialReservation,
	replacement config.FederationManagedCredentialReservation,
) error {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.managedReplaceCalls++
	current, found := s.Credentials[expected.ProjectUID]
	if !found || current != expected.Credential ||
		replacement.ProjectUID != expected.ProjectUID {
		return config.ErrFederationCredentialConflict
	}
	s.Credentials[expected.ProjectUID] = replacement.Credential
	return nil
}

// ReplaceFederationCredential replaces a credential that still has its expected
// value.
func (s *ReplicaCredentialStore) ReplaceFederationCredential(
	_ context.Context,
	replacement config.FederationCredentialReplacement,
) error {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.ReplaceCalls++
	if s.ReplaceErr != nil {
		return s.ReplaceErr
	}
	current, found := s.Credentials[replacement.ProjectUID]
	if found && current == replacement.Replacement {
		return nil
	}
	if !found || current != replacement.Expected {
		return config.ErrFederationCredentialConflict
	}
	s.Credentials[replacement.ProjectUID] = replacement.Replacement
	return nil
}

// Put stores a credential without counting a call.
func (s *ReplicaCredentialStore) Put(projectUID string, credential config.FederationCredential) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.Credentials[projectUID] = credential
}

// StoreCallCount returns the number of StoreFederationCredential calls.
func (s *ReplicaCredentialStore) StoreCallCount() int {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	return s.StoreCalls
}

// ManagedReplaces returns the number of config-managed replacements.
func (s *ReplicaCredentialStore) ManagedReplaces() int {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	return s.managedReplaceCalls
}

// SetDeleteError makes later deletes fail with err.
func (s *ReplicaCredentialStore) SetDeleteError(err error) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.deleteErr = err
}

// DeleteCallCount returns the number of DeleteFederationCredential calls.
func (s *ReplicaCredentialStore) DeleteCallCount() int {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	return s.deleteCalls
}

// ReplicaServiceParams returns valid parameters for a new push and pull replica.
func ReplicaServiceParams() replica.EnsureFederationReplicaParams {
	return replica.EnsureFederationReplicaParams{
		HubURL:               "http://hub.example",
		HubProjectID:         42,
		HubProjectUID:        ReplicaHubProjectUID,
		ProjectName:          "hub-project",
		ReplayHorizonEventID: 9,
		Credential: config.FederationCredential{
			HubURL:         "http://hub.example",
			HubProjectID:   42,
			Token:          "enrollment-token",
			Capabilities:   " push, pull, push ",
			Actor:          "sync-agent",
			AllowInsecure:  false,
			HubProjectName: "",
		},
		PushEnabled: true,
	}
}

// OpenReplicaServiceStore opens an empty SQLite store and unsets KATA_AUTH_TOKEN
// for the test.
func OpenReplicaServiceStore(t *testing.T) *sqlitestore.Store {
	t.Helper()
	unsetReplicaAuthToken(t)
	ctx := t.Context()
	store, err := testfix.OpenSQLite(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store
}

func unsetReplicaAuthToken(t *testing.T) {
	t.Helper()
	value, existed := os.LookupEnv("KATA_AUTH_TOKEN")
	require.NoError(t, os.Unsetenv("KATA_AUTH_TOKEN"))
	t.Cleanup(func() {
		if existed {
			require.NoError(t, os.Setenv("KATA_AUTH_TOKEN", value))
			return
		}
		require.NoError(t, os.Unsetenv("KATA_AUTH_TOKEN"))
	})
}

// ReplicaCredentialStoreBarrier holds saves until ReleaseStore, so a test can
// act while a join is saving.
type ReplicaCredentialStoreBarrier struct {
	*ReplicaCredentialStore
	StoreStarted chan struct{}
	storeRelease chan struct{}
	startOnce    sync.Once
	releaseOnce  sync.Once
}

// NewReplicaCredentialStoreBarrier returns an empty store that holds saves.
func NewReplicaCredentialStoreBarrier() *ReplicaCredentialStoreBarrier {
	return &ReplicaCredentialStoreBarrier{
		ReplicaCredentialStore: NewReplicaCredentialStore(),
		StoreStarted:           make(chan struct{}),
		storeRelease:           make(chan struct{}),
	}
}

// StoreFederationCredential signals StoreStarted, then waits for ReleaseStore
// before it saves.
func (s *ReplicaCredentialStoreBarrier) StoreFederationCredential(
	ctx context.Context, projectUID string, credential config.FederationCredential,
) error {
	s.startOnce.Do(func() { close(s.StoreStarted) })
	select {
	case <-s.storeRelease:
	case <-ctx.Done():
		return ctx.Err()
	}
	return s.ReplicaCredentialStore.StoreFederationCredential(ctx, projectUID, credential)
}

// ReleaseStore lets waiting and later saves continue.
func (s *ReplicaCredentialStoreBarrier) ReleaseStore() {
	s.releaseOnce.Do(func() { close(s.storeRelease) })
}

// ManagedCleanupConflictCredentialStore swaps in Replacement during a managed
// delete, so the caller sees a conflict.
type ManagedCleanupConflictCredentialStore struct {
	*ReplicaCredentialStore
	Replacement        config.FederationCredential
	ConflictOnDelete   bool
	managedDeleteCalls int
}

// DeleteManagedFederationCredential counts the call and reports a conflict
// once when ConflictOnDelete is set.
func (s *ManagedCleanupConflictCredentialStore) DeleteManagedFederationCredential(
	_ context.Context, reservation config.FederationManagedCredentialReservation,
) error {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.managedDeleteCalls++
	if s.ConflictOnDelete {
		s.ConflictOnDelete = false
		s.Credentials[reservation.ProjectUID] = s.Replacement
	}
	current, found := s.Credentials[reservation.ProjectUID]
	if !found {
		return nil
	}
	if current != reservation.Credential || !current.ManagedByConfig {
		return config.ErrFederationCredentialConflict
	}
	delete(s.Credentials, reservation.ProjectUID)
	return nil
}

// ManagedDeleteCallCount returns how many managed deletes ran.
func (s *ManagedCleanupConflictCredentialStore) ManagedDeleteCallCount() int {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	return s.managedDeleteCalls
}
