package federationtest

import (
	"context"
	"sync"

	"go.kenn.io/kata/internal/config"
)

// FakeCredentialStore is an in-memory federation credential store that records
// calls and returns injected errors. Mu guards every field.
type FakeCredentialStore struct {
	Mu                  sync.Mutex
	Credentials         map[string]config.FederationCredential
	StoreCalls          []credentialStoreCall
	ManagedReserveCalls []config.FederationManagedCredentialReservation
	managedDeleteCalls  []config.FederationManagedCredentialReservation
	DeleteCalls         []string
	RekeyCalls          []config.FederationCredentialRekey
	readErr             error
	StoreErr            error
	RekeyErr            error
	FailStoreAt         int
}

type credentialStoreCall struct {
	projectUID string
	credential config.FederationCredential
}

// NewFakeCredentialStore returns an empty store.
func NewFakeCredentialStore() *FakeCredentialStore {
	return &FakeCredentialStore{Credentials: make(map[string]config.FederationCredential)}
}

// FederationCredential returns the credential for projectUID.
func (s *FakeCredentialStore) FederationCredential(
	_ context.Context, projectUID string,
) (config.FederationCredential, bool, error) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	if s.readErr != nil {
		return config.FederationCredential{}, false, s.readErr
	}
	credential, ok := s.Credentials[projectUID]
	return credential, ok, nil
}

// StoreFederationCredential records the call and stores the credential.
func (s *FakeCredentialStore) StoreFederationCredential(
	_ context.Context, projectUID string, credential config.FederationCredential,
) error {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.StoreCalls = append(s.StoreCalls, credentialStoreCall{projectUID: projectUID, credential: credential})
	if s.StoreErr != nil && (s.FailStoreAt == 0 || len(s.StoreCalls) == s.FailStoreAt) {
		return s.StoreErr
	}
	s.Credentials[projectUID] = credential
	return nil
}

// DeleteFederationCredential records the call and removes the credential.
func (s *FakeCredentialStore) DeleteFederationCredential(
	_ context.Context, projectUID string,
) error {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.DeleteCalls = append(s.DeleteCalls, projectUID)
	delete(s.Credentials, projectUID)
	return nil
}

// RekeyFederationCredential moves a credential to another project UID.
func (s *FakeCredentialStore) RekeyFederationCredential(
	_ context.Context, rekey config.FederationCredentialRekey,
) error {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.RekeyCalls = append(s.RekeyCalls, rekey)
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
func (s *FakeCredentialStore) ReserveManagedFederationCredential(
	_ context.Context, reservation config.FederationManagedCredentialReservation,
) error {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.ManagedReserveCalls = append(s.ManagedReserveCalls, reservation)
	if existing, found := s.Credentials[reservation.ProjectUID]; found &&
		existing != reservation.Credential {
		return config.ErrFederationCredentialConflict
	}
	s.Credentials[reservation.ProjectUID] = reservation.Credential
	return nil
}

// FindManagedFederationCredential returns the matching config-managed credential.
func (s *FakeCredentialStore) FindManagedFederationCredential(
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
func (s *FakeCredentialStore) ListManagedFederationCredentials(_ context.Context) ([]config.FederationManagedCredentialReservation, error) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	var result []config.FederationManagedCredentialReservation
	for uid, credential := range s.Credentials {
		if credential.ManagedByConfig {
			result = append(result, config.FederationManagedCredentialReservation{ProjectUID: uid, Credential: credential})
		}
	}
	return result, nil
}

// DeleteManagedFederationCredential removes a config-managed credential.
func (s *FakeCredentialStore) DeleteManagedFederationCredential(
	_ context.Context, reservation config.FederationManagedCredentialReservation,
) error {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.managedDeleteCalls = append(s.managedDeleteCalls, reservation)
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
func (s *FakeCredentialStore) ReplaceManagedFederationCredential(
	_ context.Context,
	expected config.FederationManagedCredentialReservation,
	replacement config.FederationManagedCredentialReservation,
) error {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	current, found := s.Credentials[expected.ProjectUID]
	if !found || current != expected.Credential ||
		replacement.ProjectUID != expected.ProjectUID {
		return config.ErrFederationCredentialConflict
	}
	s.Credentials[expected.ProjectUID] = replacement.Credential
	return nil
}

// Get returns the credential for projectUID.
func (s *FakeCredentialStore) Get(projectUID string) (config.FederationCredential, bool) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	credential, ok := s.Credentials[projectUID]
	return credential, ok
}
