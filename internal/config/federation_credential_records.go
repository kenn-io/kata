package config

import (
	"context"

	"go.kenn.io/kata/pkg/federationprovider"
)

// FederationCredentialRecord is the redacted view of one stored credential:
// the fields needed to describe a bridge without exposing its token, helper
// command, provider state or signing source.
type FederationCredentialRecord struct {
	HubURL            string
	HubProjectID      int64
	Actor             string
	HubCatalog        string
	HubProjectName    string
	SpokeProjectName  string
	EnrollmentPending bool
	LeavePending      bool
	// TokenPresent reports only that a token is stored.
	TokenPresent                 bool
	ProviderAuthorizationPending bool
	// ProviderLocalProjectUID follows a reservation rekeyed before attachment.
	ProviderLocalProjectUID string
	ProviderEnrollment      bool
}

// Record returns the redacted view of c.
func (c FederationCredential) Record() FederationCredentialRecord {
	record := FederationCredentialRecord{
		HubURL:                       c.HubURL,
		HubProjectID:                 c.HubProjectID,
		Actor:                        c.Actor,
		HubCatalog:                   c.HubCatalog,
		HubProjectName:               c.HubProjectName,
		SpokeProjectName:             c.SpokeProjectName,
		EnrollmentPending:            c.RelayEnrollmentPending,
		LeavePending:                 c.LeavePending,
		TokenPresent:                 c.Token != "",
		ProviderAuthorizationPending: c.ProviderAuthorizationPending(),
	}
	if p := c.Provider; p != nil && c.ManagedByConfig {
		record.ProviderLocalProjectUID = p.LocalProjectUID
		record.ProviderEnrollment = p.Status != federationprovider.StatusDenied && p.Status != federationprovider.StatusReleased
	}
	return record
}

// FederationCredentialRecordReader is an optional store capability: one read
// returns every stored credential's redacted record keyed by project UID, so a
// listing does not read the store once per project.
type FederationCredentialRecordReader interface {
	FederationCredentialRecords(context.Context) (map[string]FederationCredentialRecord, error)
}

func (homeFederationCredentialStore) FederationCredentialRecords(
	_ context.Context,
) (map[string]FederationCredentialRecord, error) {
	credentials, err := ReadFederationCredentials()
	if err != nil {
		return nil, err
	}
	records := make(map[string]FederationCredentialRecord, len(credentials.Projects))
	for projectUID, credential := range credentials.Projects {
		records[projectUID] = credential.Record()
	}
	return records, nil
}
