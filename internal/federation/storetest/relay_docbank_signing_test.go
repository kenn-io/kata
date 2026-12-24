package storetest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/docbank"
	"go.kenn.io/kata/internal/docbank/docbanktest"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
	"go.kenn.io/kata/internal/federationsigning"
	"go.kenn.io/kata/internal/federationsigning/signingpolicy"
	"go.kenn.io/kata/internal/httpurl"
	"go.kenn.io/kata/internal/metadata"
)

// Every fixture origin has an explicit in-memory transport. Unknown origins
// fail rather than falling through to the real network or a local service.
type docbankFixtureRoutes struct{ routes sync.Map }

func (r *docbankFixtureRoutes) RoundTrip(req *http.Request) (*http.Response, error) {
	transport, ok := r.routes.Load(req.URL.Host)
	if !ok {
		return nil, errors.New("unregistered fixture origin")
	}
	roundTripper, ok := transport.(http.RoundTripper)
	if !ok {
		return nil, errors.New("invalid fixture transport")
	}
	return roundTripper.RoundTrip(req)
}

func (r *docbankFixtureRoutes) replace(t *testing.T, old *httptest.Server, host string) *httptest.Server {
	t.Helper()
	handler := old.Config.Handler
	old.Close()
	server := httptest.NewTestServer(t, handler)
	transport := server.Client().Transport
	server.URL = "https://" + host
	r.routes.Store(host, transport)
	return server
}

// Compose the real public upload, native credential signer, relay, receiver
// verifier, root Docbank and immediate content route. Generic body wrappers
// must not turn an unknown client length into an exact empty body.
func TestRelayDocbankSignedUploadThroughBothHops(t *testing.T) {
	testRelayDocbankSignedTransfer(t, 0)
}

// A content response may arrive beyond the ordinary ten-second control budget.
func TestRelayDocbankSignedContentTransferBudget(t *testing.T) {
	testRelayDocbankSignedTransfer(t, 11*time.Second)
}

func testRelayDocbankSignedTransfer(t *testing.T, contentDelay time.Duration) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		routes := new(docbankFixtureRoutes)
		previous, previousRemote := http.DefaultTransport, httpurl.RemoteTransport
		http.DefaultTransport, httpurl.RemoteTransport = routes, routes
		t.Cleanup(func() { http.DefaultTransport, httpurl.RemoteTransport = previous, previousRemote })
		var next int
		root, relay, leaf, issue := federationtest.NewRelayClaimChainWithSetup(t, func(node *federationtest.RelayMatrixNode) {
			next++
			node.HTTP = routes.replace(t, node.HTTP, fmt.Sprintf("node%d.example.com", next))
		})
		vaults := make(map[*federationtest.RelayMatrixNode]*docbanktest.Fake)
		for i, node := range []*federationtest.RelayMatrixNode{root, relay, leaf} {
			vault := docbanktest.New(t)
			vault.Server = routes.replace(t, vault.Server, fmt.Sprintf("vault%d.example.com", i))
			vaults[node] = vault
		}
		t.Setenv("TEST_DOCBANK_ROOT_HOP_KEY", strings.Repeat("a", 64))
		t.Setenv("TEST_DOCBANK_RELAY_HOP_KEY", strings.Repeat("b", 64))
		verifiers := make(map[*federationtest.RelayMatrixNode]*federationsigning.Verifier)
		for _, hop := range []struct {
			upstream, downstream *federationtest.RelayMatrixNode
			env, id              string
		}{{root, relay, "TEST_DOCBANK_ROOT_HOP_KEY", "root-hop"}, {relay, leaf, "TEST_DOCBANK_RELAY_HOP_KEY", "relay-hop"}} {
			source := signingpolicy.Source{KeyID: hop.id, KeyEnv: hop.env, HubURL: hop.upstream.HTTP.URL}
			enrollment, err := hop.upstream.Store.AuthorizeFederationToken(t.Context(), hop.downstream.Credential.Token, hop.upstream.Project.ID, "push")
			require.NoError(t, err)
			state := filepath.Join(t.TempDir(), "replay.state")
			require.NoError(t, federationsigning.InitializeReplayState(state))
			verifier, err := federationsigning.NewVerifier(hop.upstream.HTTP.URL, []signingpolicy.Key{{Source: source, EnrollmentID: enrollment.ID}}, state)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, verifier.Close()) })
			verifiers[hop.upstream] = verifier
			hop.downstream.Credential.Signing = &source
			require.NoError(t, hop.downstream.Credentials.StoreFederationCredential(t.Context(), hop.downstream.Project.UID, hop.downstream.Credential))
		}
		for _, node := range []*federationtest.RelayMatrixNode{root, relay, leaf} {
			server := daemon.NewServer(httpd.Config{FederationSyncOnce: func(ctx context.Context, binding db.FederationBinding, credential config.FederationCredential) error {
				return federation.SyncFederationOnce(ctx, node.Store, binding, credential, node.Credentials)
			}, DB: node.Store, FederationCredentials: node.Credentials, RootSigning: httpd.NewRootSigning(node.Signer), Auth: config.AuthConfig{Token: "bootstrap-test-token", RequireTokenIdentity: true}, FederationSigning: verifiers[node], FederationSigningRequired: verifiers[node] != nil, Docbank: docbank.NewClient(vaults[node].Server.URL, func() (string, error) { return "test-key", nil }), DocbankFolder: "/kata"})
			t.Cleanup(func() { require.NoError(t, server.Close()) })
			handler := server.Handler()
			node.Handler.Store(&handler)
		}
		// All networking is in memory; quarantine advances without real delay.
		time.Sleep(federationsigning.Quarantine)
		status, acquired := federationtest.RelayClaimAction(t, leaf, issue.UID, "acquire", "cli")
		require.Equal(t, http.StatusOK, status)
		require.True(t, acquired.Granted)
		endpoint := fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments", leaf.Project.ID, issue.UID)
		status, raw := relayDocbankRequest(t, leaf, http.MethodPost, endpoint+"?name=signed.pdf", "signed fixture bytes", "application/octet-stream")
		require.Equal(t, http.StatusOK, status, string(raw))
		var uploaded api.AddAttachmentResponseBody
		require.NoError(t, json.Unmarshal(raw, &uploaded))
		require.Equal(t, root.Store.InstanceUID(), uploaded.Attachment.Origin)
		wantSum := sha256.Sum256([]byte("signed fixture bytes"))
		require.Equal(t, hex.EncodeToString(wantSum[:]), uploaded.Attachment.SHA256)
		vaults[root].BeforeResponse = func(method, path string) {
			if method == http.MethodGet && strings.HasSuffix(path, "/content") {
				time.Sleep(contentDelay)
			}
		}
		readSignedDocbankContent(t, leaf, endpoint+"/"+uploaded.ID+"/content", "signed fixture bytes")
		// Empty content still needs a live authorized header release; io.Copy
		// makes no body Write in this case.
		emptyVersion := uuid.MustParse("6f1c2e8a-3333-4333-8333-333333333319")
		emptySum := sha256.Sum256(nil)
		vaults[root].Seed("/kata/empty.pdf", docbank.Node{ID: 501, Name: "empty.pdf", Kind: "file", CurrentVersionID: emptyVersion}, map[uuid.UUID][]byte{emptyVersion: nil})
		emptyReference, err := json.Marshal(metadata.Attachment{Origin: root.Store.InstanceUID(), Name: "empty.pdf", MediaType: "application/pdf", Size: 0, DocbankVersion: emptyVersion, SHA256: hex.EncodeToString(emptySum[:])})
		require.NoError(t, err)
		_, err = leaf.Store.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: issueIDForRelayMatrix(t, leaf, issue.UID), Actor: leaf.Account, Patch: map[string]jsontext.Value{"attachment.empty": emptyReference}})
		require.NoError(t, err)
		readSignedDocbankContent(t, leaf, endpoint+"/empty/content", "")
		require.NotEmpty(t, vaults[root].Requests())
		require.Empty(t, vaults[relay].Requests())
		require.Empty(t, vaults[leaf].Requests())
		newIssue, _, err := leaf.Store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: leaf.Project.ID, Author: leaf.Account, Title: "new signed issue"})
		require.NoError(t, err)
		endpoint = fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments", leaf.Project.ID, newIssue.UID)
		status, raw = relayDocbankRequest(t, leaf, http.MethodPost, endpoint+"?name=signed.pdf", "new signed bytes", "application/octet-stream")
		require.Equal(t, http.StatusOK, status, string(raw))
	})
}

func readSignedDocbankContent(t *testing.T, leaf *federationtest.RelayMatrixNode, endpoint, want string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, leaf.HTTP.URL+endpoint, nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+leaf.UserToken)
	resp, err := leaf.HTTP.Client().Do(req)
	require.NoError(t, err)
	defer func() { require.NoError(t, resp.Body.Close()) }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Equal(t, want, string(body))
	digest := sha256.Sum256([]byte(want))
	require.Equal(t, hex.EncodeToString(digest[:]), resp.Header.Get("X-Docbank-Blob-Hash"))
	require.Equal(t, strconv.Itoa(len(want)), resp.Header.Get("X-Docbank-Blob-Size"))
	require.Empty(t, resp.Header.Get("Set-Cookie"), "Docbank response cookies must not cross the service boundary")
}

// A forwarded link whose Docbank node and version omit blob_hash must succeed
// even when fallback content verification takes longer than both the 10-second
// control client timeout and the 60-second federation control deadline, while
// still enforcing small JSON request-body limits on link requests.
func TestRelayDocbankSignedLinkFallbackTransferBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		routes := new(docbankFixtureRoutes)
		previous, previousRemote := http.DefaultTransport, httpurl.RemoteTransport
		http.DefaultTransport, httpurl.RemoteTransport = routes, routes
		t.Cleanup(func() { http.DefaultTransport, httpurl.RemoteTransport = previous, previousRemote })
		var next int
		root, relay, leaf, issue := federationtest.NewRelayClaimChainWithSetup(t, func(node *federationtest.RelayMatrixNode) {
			next++
			node.HTTP = routes.replace(t, node.HTTP, fmt.Sprintf("node%d.example.com", next))
		})
		const data = "slow fallback link payload"
		sum := sha256.Sum256([]byte(data))
		wantHash := hex.EncodeToString(sum[:])
		version := uuid.MustParse("6f1c2e8a-8888-4888-8888-888888888819")
		slowVault := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/path":
				_ = json.MarshalWrite(w, docbank.Node{ID: 601, Path: "/kata/slow-link.pdf", Name: "slow-link.pdf", Kind: "file", Size: int64(len(data)), CurrentVersionID: version})
			case "/api/v1/versions/" + version.String():
				_ = json.MarshalWrite(w, docbank.Version{ID: version, NodeID: 601, Size: int64(len(data))})
			case "/api/v1/versions/" + version.String() + "/content":
				time.Sleep(65 * time.Second)
				w.Header().Set("X-Docbank-Blob-Hash", wantHash)
				w.Header().Set("X-Docbank-Blob-Size", strconv.Itoa(len(data)))
				_, _ = io.WriteString(w, data)
			default:
				http.NotFound(w, r)
			}
		}))
		slowVault = routes.replace(t, slowVault, "slow-vault.example.com")

		t.Setenv("TEST_DOCBANK_ROOT_HOP_KEY", strings.Repeat("a", 64))
		t.Setenv("TEST_DOCBANK_RELAY_HOP_KEY", strings.Repeat("b", 64))
		verifiers := make(map[*federationtest.RelayMatrixNode]*federationsigning.Verifier)
		for _, hop := range []struct {
			upstream, downstream *federationtest.RelayMatrixNode
			env, id              string
		}{{root, relay, "TEST_DOCBANK_ROOT_HOP_KEY", "root-hop"}, {relay, leaf, "TEST_DOCBANK_RELAY_HOP_KEY", "relay-hop"}} {
			source := signingpolicy.Source{KeyID: hop.id, KeyEnv: hop.env, HubURL: hop.upstream.HTTP.URL}
			enrollment, err := hop.upstream.Store.AuthorizeFederationToken(t.Context(), hop.downstream.Credential.Token, hop.upstream.Project.ID, "push")
			require.NoError(t, err)
			state := filepath.Join(t.TempDir(), "replay.state")
			require.NoError(t, federationsigning.InitializeReplayState(state))
			verifier, err := federationsigning.NewVerifier(hop.upstream.HTTP.URL, []signingpolicy.Key{{Source: source, EnrollmentID: enrollment.ID}}, state)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, verifier.Close()) })
			verifiers[hop.upstream] = verifier
			hop.downstream.Credential.Signing = &source
			require.NoError(t, hop.downstream.Credentials.StoreFederationCredential(t.Context(), hop.downstream.Project.UID, hop.downstream.Credential))
		}
		for _, node := range []*federationtest.RelayMatrixNode{root, relay, leaf} {
			var docClient *docbank.Client
			if node == root {
				docClient = docbank.NewClient(slowVault.URL, func() (string, error) { return "test-key", nil })
			}
			server := daemon.NewServer(httpd.Config{
				FederationSyncOnce: func(ctx context.Context, binding db.FederationBinding, credential config.FederationCredential) error {
					return federation.SyncFederationOnce(ctx, node.Store, binding, credential, node.Credentials)
				},
				DB:                        node.Store,
				FederationCredentials:     node.Credentials,
				RootSigning:               httpd.NewRootSigning(node.Signer),
				Auth:                      config.AuthConfig{Token: "bootstrap-test-token", RequireTokenIdentity: true},
				FederationSigning:         verifiers[node],
				FederationSigningRequired: verifiers[node] != nil,
				Docbank:                   docClient,
				DocbankFolder:             "/kata",
			})
			t.Cleanup(func() { require.NoError(t, server.Close()) })
			handler := server.Handler()
			node.Handler.Store(&handler)
		}
		time.Sleep(federationsigning.Quarantine)
		status, acquired := federationtest.RelayClaimAction(t, leaf, issue.UID, "acquire", "cli")
		require.Equal(t, http.StatusOK, status)
		require.True(t, acquired.Granted)

		endpoint := fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments/links", leaf.Project.ID, issue.UID)
		status, raw := relayDocbankRequest(t, leaf, http.MethodPost, endpoint, `{"actor":"`+leaf.Account+`","path":"/kata/slow-link.pdf"}`, "application/json")
		require.Equal(t, http.StatusOK, status, string(raw))
		var linked api.AddAttachmentResponseBody
		require.NoError(t, json.Unmarshal(raw, &linked))
		require.Equal(t, wantHash, linked.Attachment.SHA256)

		// Oversized JSON link bodies remain rejected by the 64 KiB federation body limit.
		oversized := `{"actor":"` + leaf.Account + `","path":"/kata/` + strings.Repeat("a", 70<<10) + `.pdf"}`
		status, raw = relayDocbankRequest(t, leaf, http.MethodPost, endpoint, oversized, "application/json")
		require.Equal(t, http.StatusRequestEntityTooLarge, status, string(raw))
	})
}
