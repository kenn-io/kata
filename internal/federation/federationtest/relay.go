package federationtest

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/testenv/pgenv"
	"go.kenn.io/kata/internal/testfix"
	"go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// RelayMatrixNode is one daemon in a relay topology.
type RelayMatrixNode struct {
	Store              db.Storage
	HTTP               *httptest.Server
	Signer             db.RootAttributionSigner
	UserToken, Account string
	Project            db.Project
	Credential         config.FederationCredential
	Credentials        *FakeCredentialStore
	// Handler lets a test restart the daemon with new signing material while
	// enrolled peers keep the same origin.
	Handler atomic.Pointer[http.Handler]
}

// Serve starts a daemon over the node's store with its current signer.
func (n *RelayMatrixNode) Serve(t *testing.T) {
	t.Helper()
	server := daemon.NewServer(httpd.Config{FederationSyncOnce: func(ctx context.Context, binding db.FederationBinding, credential config.FederationCredential) error {
		return federation.SyncFederationOnce(ctx, n.Store, binding, credential, n.Credentials)
	}, DB: n.Store, FederationCredentials: n.Credentials, RootSigning: httpd.NewRootSigning(n.Signer), Auth: config.AuthConfig{Token: "bootstrap-test-token", RequireTokenIdentity: true}})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	handler := server.Handler()
	n.Handler.Store(&handler)
}

// UseRootKey restarts the node's daemon with private as its loaded root key;
// nil models a daemon started without its key file.
func (n *RelayMatrixNode) UseRootKey(t *testing.T, private ed25519.PrivateKey) {
	t.Helper()
	n.Signer.PrivateKey = private
	n.Serve(t)
}

// NewRelayMatrixNode starts a node on a new store of the given backend.
func NewRelayMatrixNode(t *testing.T, backend, account string, withVectors ...bool) *RelayMatrixNode {
	t.Helper()
	return NewRelayMatrixNodeFromStore(t, OpenRelayMatrixStore(t, backend, len(withVectors) > 0 && withVectors[0]), account)
}

// OpenRelayMatrixStore opens a fresh store for one node; opts let a test lower
// a store-level limit before the node serves.
func OpenRelayMatrixStore(t *testing.T, backend string, withVectors bool, opts ...db.OpenOption) db.Storage {
	t.Helper()
	var store db.Storage
	if backend == "sqlite" {
		path := filepath.Join(t.TempDir(), "kata.db")
		if len(opts) == 0 {
			// Most nodes take a copy of a schema-ready database instead of
			// installing the schema again.
			s, err := testfix.OpenSQLite(t.Context(), path)
			require.NoError(t, err)
			store = s
		} else {
			s, err := sqlitestore.Open(t.Context(), path, opts...)
			require.NoError(t, err)
			store = s
		}
	} else {
		var dsn string
		var cleanup func()
		if withVectors {
			dsn, cleanup = pgenv.NewPostgresWithPgvectorContainer(t, t.Context())
		} else {
			dsn, cleanup = pgstoretest.NewDatabase(t, t.Context())
		}
		t.Cleanup(cleanup)
		s, err := pgstore.Open(t.Context(), dsn, opts...)
		require.NoError(t, err)
		store = s
	}
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store
}

// NewRelayMatrixNodeFromStore starts a node on store with a token for account.
func NewRelayMatrixNodeFromStore(t *testing.T, store db.Storage, account string) *RelayMatrixNode {
	t.Helper()
	_, private, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	signer := db.RootAttributionSigner{AuthorityUID: store.InstanceUID(), PrivateKey: private}
	_, _, err = store.CreateAPIToken(t.Context(), db.CreateAPITokenParams{Actor: account, AdminActor: "admin", PlaintextToken: "relay-matrix-user-test-token"})
	require.NoError(t, err)
	credentials := NewFakeCredentialStore()
	node := &RelayMatrixNode{Store: store, Signer: signer, UserToken: "relay-matrix-user-test-token", Account: account, Credentials: credentials}
	node.Serve(t)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		(*node.Handler.Load()).ServeHTTP(w, r)
	}))
	t.Cleanup(httpServer.Close)
	node.HTTP = httpServer
	return node
}

// EnrollRelayMatrixReplica enrolls local at upstream and adopts the project.
func EnrollRelayMatrixReplica(t *testing.T, upstream, local *RelayMatrixNode, alias string, downstream bool) {
	t.Helper()
	apiClient, err := client.NewWithBearer(t.Context(), upstream.HTTP.URL, upstream.UserToken)
	require.NoError(t, err)
	response, err := apiClient.CreateFederationEnrollmentWithResponse(t.Context(), &generated.CreateFederationEnrollmentRequestOptions{Body: &generated.CreateFederationEnrollmentBody{
		ProjectID: upstream.Project.ID, SpokeInstanceUID: local.Store.InstanceUID(), Capabilities: "claim,pull,push",
		Relay: &generated.RelayEnrollmentOptions{ProtocolVersion: 1, ServeDownstream: &downstream},
	}})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode, string(response.Body))
	var grant api.FederationEnrollmentOut
	require.NoError(t, json.Unmarshal(response.Body, &grant))
	require.NotNil(t, grant.Relay)
	AdoptRelayMatrixReplica(t, upstream, local, alias, grant)
	require.NoError(t, federation.PinRelayRootAuthority(t.Context(), local.Store, *grant.Relay))
	_, err = local.Store.SetRelayBindingConfig(t.Context(), local.Project.ID, db.RelayBindingConfig{ProtocolVersion: grant.Relay.ProtocolVersion, BindingUID: grant.Relay.BindingUID, UpstreamInstanceUID: grant.Relay.UpstreamInstanceUID, AuthorityUID: grant.Relay.Root.AuthorityUID, HubPath: grant.Relay.HubPath, LocalActor: local.Account, ServeDownstream: downstream, ResetEpoch: grant.Relay.ResetEpoch})
	require.NoError(t, err)
}

// AdoptRelayMatrixReplica creates local's replica of upstream's project from an
// enrollment grant.
func AdoptRelayMatrixReplica(t *testing.T, upstream, local *RelayMatrixNode, alias string, grant api.FederationEnrollmentOut) {
	t.Helper()
	project, err := local.Store.CreateProject(t.Context(), alias)
	require.NoError(t, err)
	adopted, err := local.Store.AdoptProjectIntoFederation(t.Context(), db.AdoptProjectIntoFederationParams{ProjectID: project.ID, HubURL: upstream.HTTP.URL, HubProjectID: upstream.Project.ID, HubProjectUID: upstream.Project.UID, Actor: grant.Actor, EmptyOnly: true})
	require.NoError(t, err)
	local.Project = adopted.Project
	binding := adopted.Binding
	binding.Enabled = true
	binding.PushEnabled = true
	_, err = local.Store.UpsertFederationBinding(t.Context(), binding)
	require.NoError(t, err)
	local.Credential = config.FederationCredential{HubURL: upstream.HTTP.URL, HubProjectID: upstream.Project.ID, Token: grant.Token, Actor: grant.Actor, Capabilities: grant.Capabilities}
	require.NoError(t, local.Credentials.StoreFederationCredential(t.Context(), local.Project.UID, local.Credential))
}

// SyncRelayMatrixNode runs one sync of the node with its upstream.
func SyncRelayMatrixNode(t *testing.T, node *RelayMatrixNode) {
	t.Helper()
	binding, err := node.Store.FederationBindingByProject(t.Context(), node.Project.ID)
	require.NoError(t, err)
	require.NoError(t, federation.SyncFederationOnce(t.Context(), node.Store, binding, node.Credential))
}

// NewRelayClaimChain starts a root, a relay, and a leaf that share one project.
func NewRelayClaimChain(t *testing.T) (*RelayMatrixNode, *RelayMatrixNode, *RelayMatrixNode, db.Issue) {
	t.Helper()
	return NewRelayClaimChainWithSetup(t, nil)
}

// NewRelayClaimChainWithSetup is NewRelayClaimChain with a hook that runs before
// the nodes sync.
func NewRelayClaimChainWithSetup(t *testing.T, setup func(*RelayMatrixNode)) (*RelayMatrixNode, *RelayMatrixNode, *RelayMatrixNode, db.Issue) {
	t.Helper()
	root := NewRelayMatrixNode(t, "sqlite", "company-member")
	if setup != nil {
		setup(root)
	}
	project, err := root.Store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root.Project = project
	_, err = root.Store.UpsertFederationBinding(t.Context(), db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleHub,
		HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true,
	})
	require.NoError(t, err)
	public := root.Signer.PrivateKey.Public().(ed25519.PublicKey)
	require.NoError(t, root.Store.PinRootAuthority(t.Context(), db.RootKeyPin{
		ProjectUID: project.UID, AuthorityUID: root.Store.InstanceUID(),
		KeyID: db.RootPublicKeyID(public), PublicKey: public,
	}))
	issue, _, err := root.Store.CreateIssue(feddb.WithRootAttribution(t.Context(), root.Signer, root.Account), db.CreateIssueParams{
		ProjectID: project.ID, Author: root.Account, Title: "claim target",
	})
	require.NoError(t, err)

	relay := NewRelayMatrixNode(t, "sqlite", "personal-member")
	leaf := NewRelayMatrixNode(t, "sqlite", "leaf-member")
	if setup != nil {
		setup(relay)
		setup(leaf)
	}
	EnrollRelayMatrixReplica(t, root, relay, "relay-project", true)
	SyncRelayMatrixNode(t, relay)
	EnrollRelayMatrixReplica(t, relay, leaf, "leaf-project", false)
	SyncRelayMatrixNode(t, leaf)
	return root, relay, leaf, issue
}

// RelayClaimAction sends a claim action to a node and returns its response.
func RelayClaimAction(t *testing.T, node *RelayMatrixNode, issueUID, action, kind string) (int, api.ClaimActionResponseBody) {
	t.Helper()
	raw, err := json.Marshal(api.ClaimActionBody{Holder: "forged-holder-label", ClientKind: kind, ClaimKind: "timed", TTLSeconds: 300})
	require.NoError(t, err)
	path := fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/lease/actions/%s", node.HTTP.URL, node.Project.ID, issueUID, action)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, path, bytes.NewReader(raw))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+node.UserToken)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	require.NoError(t, err)
	var output api.ClaimActionResponseBody
	if resp.StatusCode == http.StatusOK {
		require.NoError(t, json.Unmarshal(data, &output))
	}
	return resp.StatusCode, output
}

// NewRecoveryRoot starts a root node with one pinned project.
func NewRecoveryRoot(t *testing.T, backend string) *RelayMatrixNode {
	t.Helper()
	root := NewRelayMatrixNode(t, backend, "root-member")
	project, err := root.Store.CreateProject(t.Context(), "shared-project")
	require.NoError(t, err)
	root.Project = project
	_, err = root.Store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	public := root.Signer.PrivateKey.Public().(ed25519.PublicKey)
	require.NoError(t, root.Store.PinRootAuthority(t.Context(), db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.Store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	return root
}
