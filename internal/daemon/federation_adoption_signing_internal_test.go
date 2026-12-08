package daemon

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/federationsigning/signingpolicy"
	"go.kenn.io/kata/internal/uid"
)

// A hub can start requiring request signing after an interrupted adoption
// saved an unsigned credential. The retry's signing source must replace that
// exact credential; a retained source is kept, and a credential that changed
// underneath the retry is refused.
func TestAdoptionCredentialWithSigningPersistsRetrySource(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	store := config.DefaultFederationCredentialStore()
	projectUID, err := uid.New()
	require.NoError(t, err)
	unsigned := config.FederationCredential{HubURL: "https://hub.example", HubProjectID: 7, Token: "candidate-test-token", Actor: "member", Capabilities: "claim,pull,push", ManagedByConfig: true, HubCatalog: "selected-hub", SpokeProjectName: "spoke-project", RequestedActor: "local-member", RelayEnrollmentPending: true}
	require.NoError(t, store.StoreFederationCredential(t.Context(), projectUID, unsigned))
	source := &signingpolicy.Source{KeyID: "bridge-key", KeyEnv: "TEST_BRIDGE_SIGNING_KEY"}

	signed, err := adoptionCredentialWithSigning(t.Context(), store, projectUID, unsigned, source)
	require.NoError(t, err)
	require.Equal(t, source, signed.Signing)
	saved, found, err := store.FederationCredential(t.Context(), projectUID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, source, saved.Signing, "the retry's signing source is saved, not only validated")

	kept, err := adoptionCredentialWithSigning(t.Context(), store, projectUID, saved, &signingpolicy.Source{KeyID: "other-key", KeyEnv: "OTHER"})
	require.NoError(t, err)
	require.Equal(t, source, kept.Signing, "a retained source already won selection")

	stale := unsigned
	stale.Token = "replaced-test-token"
	_, err = adoptionCredentialWithSigning(t.Context(), store, projectUID, stale, source)
	failure, ok := err.(*api.APIError) //nolint:errorlint // The helper returns the API error directly.
	require.True(t, ok, "%v", err)
	require.Equal(t, "federation_adoption_conflict", failure.Code)
}
