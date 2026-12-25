package storetest

import (
	"crypto/ed25519"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

func TestCronSummaryRelayMetadataCapabilities(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := daemontest.NewProjectAccessFixture(t, store)
		_, err := store.EnableProjectFederation(t.Context(), f.Private.ID, "admin")
		require.NoError(t, err)
		public, _, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		require.NoError(t, store.PinRootAuthority(t.Context(), db.RootKeyPin{ProjectUID: f.Private.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
		parent, err := store.ResolveAPIToken(t.Context(), "member-test-token")
		require.NoError(t, err)
		grant, err := store.CreateRelayEnrollment(t.Context(), db.CreateRelayEnrollmentParams{ProjectID: f.Private.ID, ParentTokenID: parent.ID, SpokeInstanceUID: "00000000000000000000000008", ProtocolVersion: db.RelayProtocolVersion, Token: "summary-relay-fixture-token"})
		require.NoError(t, err)
		code, headers, raw := f.Request(t, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/federation/metadata", f.Private.ID), "", nil, map[string]string{"Authorization": "Bearer " + grant.Token, feddb.EventFeaturesHeader: feddb.SupportedEventFeatures})
		require.Equal(t, 200, code, string(raw))
		require.Equal(t, feddb.SupportedEventFeatures, headers.Get(feddb.EventFeaturesHeader))
	})
}
