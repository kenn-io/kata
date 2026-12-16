package config

import "context"

// FederationCredentialRecordReader is an optional store capability: one read
// returns every stored credential's redacted record keyed by project UID, so a
// listing does not read the store once per project.
type FederationCredentialRecordReader interface {
	FederationCredentialRecords(context.Context) (map[string]FederationCredentialMetadata, error)
}

func (homeFederationCredentialStore) FederationCredentialRecords(
	_ context.Context,
) (map[string]FederationCredentialMetadata, error) {
	credentials, err := ReadFederationCredentials()
	if err != nil {
		return nil, err
	}
	records := make(map[string]FederationCredentialMetadata, len(credentials.Projects))
	for projectUID, credential := range credentials.Projects {
		records[projectUID] = credential.Metadata()
	}
	return records, nil
}
