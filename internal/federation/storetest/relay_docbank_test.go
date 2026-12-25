package storetest

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"uuid"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/docbank"
	"go.kenn.io/kata/internal/docbank/docbanktest"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
	"go.kenn.io/kata/internal/jsonl"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/testfix"
)

func TestRelayDocbankReadAfterRootNewInstanceRestore(t *testing.T) {
	for _, direct := range []bool{true, false} {
		t.Run(fmt.Sprintf("direct=%t", direct), func(t *testing.T) {
			root, relay, leaf, issue := federationtest.NewRelayClaimChain(t)
			vault := docbanktest.New(t)
			serveRelayDocbank(t, root, vault)
			serveRelayDocbank(t, relay, nil)
			serveRelayDocbank(t, leaf, nil)
			node := leaf
			if direct {
				node = relay
			}
			code, acquired := federationtest.RelayClaimAction(t, node, issue.UID, "acquire", "")
			require.Equal(t, http.StatusOK, code)
			require.True(t, acquired.Granted)
			endpoint := fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments", node.Project.ID, issue.UID)
			status, raw := relayDocbankRequest(t, node, http.MethodPost, endpoint+"?name=report.pdf", "root document", "application/octet-stream")
			require.Equal(t, http.StatusOK, status, string(raw))
			var out api.AddAttachmentResponseBody
			require.NoError(t, json.Unmarshal(raw, &out))
			var backup bytes.Buffer
			require.NoError(t, jsonl.Export(t.Context(), root.Store, &backup, jsonl.ExportOptions{IncludeDeleted: true}))
			restored := federationtest.OpenRelayMatrixStore(t, "sqlite", false)
			require.NoError(t, jsonl.ImportWithOptions(t.Context(), bytes.NewReader(backup.Bytes()), restored, jsonl.ImportOptions{NewInstance: true}))
			root.Store = restored
			root.Signer.AuthorityUID = restored.InstanceUID()
			serveRelayDocbank(t, root, vault)
			status, raw = relayDocbankRequest(t, node, http.MethodGet, endpoint+"/"+out.ID+"/content", "", "")
			require.Equal(t, http.StatusOK, status, string(raw))
			require.Equal(t, "root document", string(raw))
		})
	}
}

func TestRelayDocbankWritesAfterRootNewInstanceRestore(t *testing.T) {
	for _, direct := range []bool{true, false} {
		t.Run(fmt.Sprintf("direct=%t", direct), func(t *testing.T) {
			root, relay, leaf, issue := federationtest.NewRelayClaimChain(t)
			vault := docbanktest.New(t)
			authority := root.Store.InstanceUID()
			var backup bytes.Buffer
			require.NoError(t, jsonl.Export(t.Context(), root.Store, &backup, jsonl.ExportOptions{IncludeDeleted: true}))
			restored := federationtest.OpenRelayMatrixStore(t, "sqlite", false)
			require.NoError(t, jsonl.ImportWithOptions(t.Context(), bytes.NewReader(backup.Bytes()), restored, jsonl.ImportOptions{NewInstance: true}))
			require.NotEqual(t, authority, restored.InstanceUID())
			root.Store = restored
			serveRelayDocbank(t, root, vault)
			serveRelayDocbank(t, relay, nil)
			serveRelayDocbank(t, leaf, nil)
			node := leaf
			if direct {
				node = relay
			}
			binding, err := node.Store.FederationBindingByProject(t.Context(), node.Project.ID)
			require.NoError(t, err)
			require.Equal(t, authority, binding.RelayConfig.AuthorityUID)
			code, claim := federationtest.RelayClaimAction(t, node, issue.UID, "acquire", "")
			require.Equal(t, http.StatusOK, code)
			require.True(t, claim.Granted)
			version := uuid.MustParse("6f1c2e8a-2222-4222-8222-222222222222")
			vault.Seed("/kata/link.pdf", docbank.Node{ID: 42, Name: "link.pdf", Kind: "file", CurrentVersionID: version}, map[uuid.UUID][]byte{version: []byte("linked document")})
			endpoint := fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments", node.Project.ID, issue.UID)
			for _, operation := range []struct{ path, body, typ string }{
				{"?name=report.pdf", "root document", "application/octet-stream"},
				{"/links", `{"path":"/kata/link.pdf"}`, "application/json"},
			} {
				status, raw := relayDocbankRequest(t, node, http.MethodPost, endpoint+operation.path, operation.body, operation.typ)
				require.Equal(t, http.StatusOK, status, string(raw))
				var out api.AddAttachmentResponseBody
				require.NoError(t, json.Unmarshal(raw, &out))
				require.Equal(t, authority, out.Attachment.Origin)
				stored, err := node.Store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				var values map[string]metadata.Attachment
				require.NoError(t, json.Unmarshal([]byte(stored.Metadata), &values))
				require.Equal(t, authority, values[metadata.AttachmentPrefix+out.ID].Origin)
				status, raw = relayDocbankRequest(t, node, http.MethodGet, endpoint+"/"+out.ID+"/content", "", "")
				require.Equal(t, http.StatusOK, status, string(raw))
			}
		})
	}
}

func serveRelayDocbank(t *testing.T, node *federationtest.RelayMatrixNode, f *docbanktest.Fake, syncOverride ...func(context.Context, db.FederationBinding, config.FederationCredential) error) {
	t.Helper()
	cfg := httpd.Config{FederationSyncOnce: func(ctx context.Context, binding db.FederationBinding, credential config.FederationCredential) error {
		return federation.SyncFederationOnce(ctx, node.Store, binding, credential, node.Credentials)
	}, DB: node.Store, FederationCredentials: node.Credentials,
		RootSigning: httpd.NewRootSigning(node.Signer), Auth: config.AuthConfig{Token: "bootstrap-test-token", RequireTokenIdentity: true}, DocbankFolder: "/kata"}
	if len(syncOverride) > 0 {
		cfg.FederationSyncOnce = syncOverride[0]
	}
	if f != nil {
		cfg.Docbank = docbank.NewClient(f.Server.URL, func() (string, error) { return "test-key", nil })
	}
	server := daemon.NewServer(cfg)
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	handler := server.Handler()
	node.Handler.Store(&handler)
}

func relayDocbankRequest(t *testing.T, node *federationtest.RelayMatrixNode, method, endpoint, body, typ string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, node.HTTP.URL+endpoint, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+node.UserToken)
	if typ != "" {
		req.Header.Set("Content-Type", typ)
	}
	resp, err := node.HTTP.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, raw
}

func TestRelayDocbankUploadAndImmediateContent(t *testing.T) {
	root, relay, leaf, issue := federationtest.NewRelayClaimChain(t)
	rootVault := docbanktest.New(t)
	serveRelayDocbank(t, root, rootVault)
	serveRelayDocbank(t, relay, nil)
	serveRelayDocbank(t, leaf, nil)
	var rootPreflights, relayPreflights, relayClaimLookups atomic.Int32
	for _, entry := range []struct {
		node  *federationtest.RelayMatrixNode
		count *atomic.Int32
	}{{root, &rootPreflights}, {relay, &relayPreflights}} {
		previous := *entry.node.Handler.Load()
		var wrapped http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/federation/docbank/capabilities") {
				entry.count.Add(1)
			}
			if entry.node == relay && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/lease") {
				relayClaimLookups.Add(1)
			}
			previous.ServeHTTP(w, r)
		})
		entry.node.Handler.Store(&wrapped)
	}
	code, acquired := federationtest.RelayClaimAction(t, leaf, issue.UID, "acquire", "cli")
	require.Equal(t, http.StatusOK, code)
	require.True(t, acquired.Granted)
	endpoint := fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments", leaf.Project.ID, issue.UID)
	status, raw := relayDocbankRequest(t, leaf, http.MethodPost, endpoint+"?name=report.pdf", "root document", "application/octet-stream")
	require.Equal(t, http.StatusOK, status, string(raw))
	require.Positive(t, relayClaimLookups.Load())
	var out api.AddAttachmentResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Equal(t, root.Store.InstanceUID(), out.Attachment.Origin)
	require.Positive(t, rootPreflights.Load())
	require.Positive(t, relayPreflights.Load())
	local, err := leaf.Store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Contains(t, local.Metadata, out.ID)
	rootBeforeRead, relayBeforeRead := rootPreflights.Load(), relayPreflights.Load()
	status, raw = relayDocbankRequest(t, leaf, http.MethodGet, endpoint+"/"+out.ID+"/content", "", "")
	require.Equal(t, http.StatusOK, status, string(raw))
	require.Equal(t, "root document", string(raw))
	require.Equal(t, rootBeforeRead, rootPreflights.Load())
	require.Equal(t, relayBeforeRead, relayPreflights.Load())
	status, raw = relayDocbankRequest(t, leaf, http.MethodPost, endpoint+"?name=second.pdf", "second document", "application/octet-stream")
	require.Equal(t, http.StatusOK, status, string(raw))
	version := uuid.MustParse("6f1c2e8a-2222-4222-8222-222222222222")
	rootVault.Seed("/kata/link.pdf", docbank.Node{ID: 42, Name: "link.pdf", Kind: "file", CurrentVersionID: version}, map[uuid.UUID][]byte{version: []byte("linked document")})
	relayClaimLookups.Store(0)
	status, raw = relayDocbankRequest(t, leaf, http.MethodPost, endpoint+"/links", `{"path":"/kata/link.pdf"}`, "application/json")
	require.Equal(t, http.StatusOK, status, string(raw))
	require.Positive(t, relayClaimLookups.Load())
	federationtest.SyncRelayMatrixNode(t, leaf)
	federationtest.SyncRelayMatrixNode(t, relay)
	federationtest.SyncRelayMatrixNode(t, leaf)
	for _, node := range []*federationtest.RelayMatrixNode{root, relay, leaf} {
		stored, err := node.Store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		var values map[string]metadata.Attachment
		require.NoError(t, json.Unmarshal([]byte(stored.Metadata), &values))
		require.Equal(t, out.Attachment, values[metadata.AttachmentPrefix+out.ID])
	}
}

func TestRelayDocbankContentAfterDetach(t *testing.T) {
	root, relay, leaf, issue := federationtest.NewRelayClaimChain(t)
	vault := docbanktest.New(t)
	serveRelayDocbank(t, root, vault)
	serveRelayDocbank(t, relay, nil)
	serveRelayDocbank(t, leaf, nil)
	status, claim := federationtest.RelayClaimAction(t, leaf, issue.UID, "acquire", "")
	require.Equal(t, http.StatusOK, status)
	require.True(t, claim.Granted)
	endpoint := fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments", leaf.Project.ID, issue.UID)
	status, raw := relayDocbankRequest(t, leaf, http.MethodPost, endpoint+"?name=report.pdf", "root document", "application/octet-stream")
	require.Equal(t, http.StatusOK, status, string(raw))
	var out api.AddAttachmentResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
	status, raw = relayDocbankRequest(t, leaf, http.MethodGet, endpoint+"/"+out.ID+"/content", "", "")
	require.Equal(t, http.StatusOK, status, string(raw))
	require.Equal(t, "root document", string(raw))
	detacher, ok := leaf.Store.(feddb.RelayLocalDetacher)
	require.True(t, ok)
	_, err := detacher.DetachRelayReplicaLocally(t.Context(), leaf.Project.ID)
	require.NoError(t, err)
	status, raw = relayDocbankRequest(t, leaf, http.MethodGet, endpoint+"/"+out.ID+"/content", "", "")
	require.Equal(t, http.StatusGone, status, string(raw))
	require.Contains(t, string(raw), "attachment_origin_unavailable")
}

func TestRelayDocbankOfflineNeverUsesLocalVault(t *testing.T) {
	root, _, leaf, _ := federationtest.NewRelayClaimChain(t)
	rootVault, localVault := docbanktest.New(t), docbanktest.New(t)
	serveRelayDocbank(t, root, rootVault)
	serveRelayDocbank(t, leaf, localVault)
	pending, _, err := leaf.Store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: leaf.Project.ID, Author: leaf.Account, Title: "pending attachment issue"})
	require.NoError(t, err)
	endpoint := fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments", leaf.Project.ID, pending.UID)
	status, raw := relayDocbankRequest(t, leaf, http.MethodPost, endpoint+"?name=report.pdf", "pending document", "application/octet-stream")
	require.Equal(t, http.StatusOK, status, string(raw))
	var out api.AddAttachmentResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
	root.HTTP.Close()
	status, raw = relayDocbankRequest(t, leaf, http.MethodGet, endpoint+"/"+out.ID+"/content", "", "")
	require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
	require.Contains(t, string(raw), "federation_offline")
	status, raw = relayDocbankRequest(t, leaf, http.MethodPost, endpoint+"?name=report.pdf", "offline document", "application/octet-stream")
	require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
	require.Empty(t, localVault.Requests())
}

func TestRelayDocbankLinkUsesRootAndRefusesSubtreeEscape(t *testing.T) {
	root, _, leaf, issue := federationtest.NewRelayClaimChain(t)
	f := docbanktest.New(t)
	version := uuid.MustParse("6f1c2e8a-2222-4222-8222-222222222222")
	f.Seed("/kata/report.pdf", docbank.Node{ID: 42, Name: "report.pdf", Kind: "file", CurrentVersionID: version}, map[uuid.UUID][]byte{version: []byte("root document")})
	f.Seed("/private/report.pdf", docbank.Node{ID: 43, Name: "report.pdf", Kind: "file", CurrentVersionID: version}, nil)
	serveRelayDocbank(t, root, f)
	localVault := docbanktest.New(t)
	localVault.Seed("/local/report.pdf", docbank.Node{ID: 99, Name: "report.pdf", Kind: "file", CurrentVersionID: version}, map[uuid.UUID][]byte{version: []byte("local document")})
	serveRelayDocbank(t, leaf, localVault)
	legacy, err := json.Marshal(metadata.Attachment{Name: "report.pdf", MediaType: "application/pdf", Size: 14, DocbankVersion: version})
	require.NoError(t, err)
	_, err = leaf.Store.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: issueIDForRelayMatrix(t, leaf, issue.UID), Actor: leaf.Account, Patch: map[string]jsontext.Value{"attachment.legacy": legacy}})
	require.NoError(t, err)
	endpoint := fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments/links", leaf.Project.ID, issue.UID)
	status, raw := relayDocbankRequest(t, leaf, http.MethodPost, endpoint, `{"path":"/kata/report.pdf","reuse_existing":true}`, "application/json")
	require.Equal(t, http.StatusOK, status, string(raw))
	var first, second api.AddAttachmentResponseBody
	require.NoError(t, json.Unmarshal(raw, &first))
	require.Equal(t, root.Store.InstanceUID(), first.Attachment.Origin)
	require.NotEqual(t, "legacy", first.ID)
	contentEndpoint := strings.TrimSuffix(endpoint, "/links")
	status, raw = relayDocbankRequest(t, leaf, http.MethodGet, contentEndpoint+"/"+first.ID+"/content", "", "")
	require.Equal(t, http.StatusOK, status, string(raw))
	require.Equal(t, "root document", string(raw))
	status, raw = relayDocbankRequest(t, leaf, http.MethodPost, endpoint, `{"node_id":42,"reuse_existing":true}`, "application/json")
	require.Equal(t, http.StatusOK, status, string(raw))
	require.NoError(t, json.Unmarshal(raw, &second))
	require.Equal(t, first.ID, second.ID)
	for _, body := range []string{`{"path":"/private/report.pdf"}`, `{"node_id":43}`} {
		status, raw = relayDocbankRequest(t, leaf, http.MethodPost, endpoint, body, "application/json")
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), "move the file into the configured folder")
	}
}

func TestRelayDocbankUnsupportedPreflightLeavesUploadUnread(t *testing.T) {
	root, relay, leaf, issue := federationtest.NewRelayClaimChain(t)
	serveRelayDocbank(t, root, docbanktest.New(t))
	serveRelayDocbank(t, relay, nil)
	serveRelayDocbank(t, leaf, nil)
	status, acquired := federationtest.RelayClaimAction(t, leaf, issue.UID, "acquire", "")
	require.Equal(t, http.StatusOK, status)
	require.True(t, acquired.Granted)
	previous := *relay.Handler.Load()
	var unsupported http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/federation/docbank/capabilities") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"code":"not_found"}}`)
			return
		}
		previous.ServeHTTP(w, r)
	})
	relay.Handler.Store(&unsupported)
	body := &testfix.ReadCountingBody{}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments?name=file.pdf", leaf.Project.ID, issue.UID), body)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Authorization", "Bearer "+leaf.UserToken)
	response := httptest.NewRecorder()
	(*leaf.Handler.Load()).ServeHTTP(response, req)
	require.Equal(t, http.StatusServiceUnavailable, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), "docbank_forward_unsupported")
	require.Zero(t, body.Reads)
}

func TestRelayDocbankNewIssueCanAttachImmediately(t *testing.T) {
	for _, operation := range []string{"upload", "link"} {
		t.Run(operation, func(t *testing.T) {
			root, _, leaf, _ := federationtest.NewRelayClaimChain(t)
			vault := docbanktest.New(t)
			serveRelayDocbank(t, root, vault)
			pending, _, err := leaf.Store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: leaf.Project.ID, Author: leaf.Account, Title: "new shared issue"})
			require.NoError(t, err)
			endpoint := fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments", leaf.Project.ID, pending.UID)
			var status int
			var raw []byte
			if operation == "upload" {
				status, raw = relayDocbankRequest(t, leaf, http.MethodPost, endpoint+"?name=report.pdf", "new report", "application/octet-stream")
			} else {
				version := uuid.MustParse("6f1c2e8a-2222-4222-8222-222222222222")
				vault.Seed("/kata/report.pdf", docbank.Node{ID: 42, Name: "report.pdf", Kind: "file", CurrentVersionID: version}, map[uuid.UUID][]byte{version: []byte("linked report")})
				status, raw = relayDocbankRequest(t, leaf, http.MethodPost, endpoint+"/links", `{"path":"/kata/report.pdf"}`, "application/json")
			}
			require.Equal(t, http.StatusOK, status, string(raw))
			var out api.AddAttachmentResponseBody
			require.NoError(t, json.Unmarshal(raw, &out))
			require.Equal(t, root.Store.InstanceUID(), out.Attachment.Origin)
			status, raw = relayDocbankRequest(t, leaf, http.MethodGet, endpoint+"/"+out.ID+"/content", "", "")
			require.Equal(t, http.StatusOK, status, string(raw))
			if operation == "upload" {
				require.Equal(t, "new report", string(raw))
			} else {
				require.Equal(t, "linked report", string(raw))
			}
			closeBody := fmt.Sprintf(`{"reason":"done","message":"Delivered and checked the new report for this issue.","evidence":[{"type":"attachment","attachment_id":%q}]}`, out.ID)
			status, raw = relayDocbankRequest(t, leaf, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/issues/%s/actions/close", leaf.Project.ID, pending.UID), closeBody, "application/json")
			require.Equal(t, http.StatusOK, status, string(raw))
		})
	}
}

func TestRelayDocbankNewIssueSyncFailureAndRebind(t *testing.T) {
	for _, mode := range []string{"failure", "rebind"} {
		t.Run(mode, func(t *testing.T) {
			root, _, leaf, _ := federationtest.NewRelayClaimChain(t)
			vault := docbanktest.New(t)
			serveRelayDocbank(t, root, vault)
			serveRelayDocbank(t, leaf, nil, func(ctx context.Context, binding db.FederationBinding, credential config.FederationCredential) error {
				if mode == "failure" {
					return errors.New("fixture sync failure")
				}
				if err := federation.SyncFederationOnce(ctx, leaf.Store, binding, credential, leaf.Credentials); err != nil {
					return err
				}
				_, err := leaf.Store.RebindFederationBinding(ctx, db.RebindFederationBindingParams{ProjectID: binding.ProjectID, ExpectedHubURL: binding.HubURL, ExpectedAllowInsecure: binding.AllowInsecure, HubProjectID: binding.HubProjectID, HubProjectUID: binding.HubProjectUID, TargetHubURL: "http://127.0.0.1:1"})
				return err
			})
			issue, _, err := leaf.Store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: leaf.Project.ID, Author: leaf.Account, Title: "pending issue"})
			require.NoError(t, err)
			endpoint := fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments?name=report.pdf", leaf.Project.ID, issue.UID)
			status, raw := relayDocbankRequest(t, leaf, http.MethodPost, endpoint, "fixture bytes", "application/octet-stream")
			require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
			require.Empty(t, vault.Requests())
			stored, err := leaf.Store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.JSONEq(t, "{}", string(stored.Metadata))
		})
	}
}

func TestRelayDocbankNewIssueAcrossTwoRelays(t *testing.T) {
	root := federationtest.NewRelayMatrixNode(t, "sqlite", "root-member")
	project, err := root.Store.CreateProject(t.Context(), "shared")
	require.NoError(t, err)
	root.Project = project
	_, err = root.Store.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	public := root.Signer.PrivateKey.Public().(ed25519.PublicKey)
	require.NoError(t, root.Store.PinRootAuthority(t.Context(), db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: root.Store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	upper := federationtest.NewRelayMatrixNode(t, "sqlite", "upper-member")
	lower := federationtest.NewRelayMatrixNode(t, "sqlite", "lower-member")
	leaf := federationtest.NewRelayMatrixNode(t, "sqlite", "leaf-member")
	federationtest.EnrollRelayMatrixReplica(t, root, upper, "upper", true)
	federationtest.SyncRelayMatrixNode(t, upper)
	federationtest.EnrollRelayMatrixReplica(t, upper, lower, "lower", true)
	federationtest.SyncRelayMatrixNode(t, lower)
	federationtest.EnrollRelayMatrixReplica(t, lower, leaf, "leaf", false)
	federationtest.SyncRelayMatrixNode(t, leaf)
	vault := docbanktest.New(t)
	serveRelayDocbank(t, root, vault)
	issue, _, err := leaf.Store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: leaf.Project.ID, Author: leaf.Account, Title: "new issue"})
	require.NoError(t, err)
	federationtest.SyncRelayMatrixNode(t, leaf)
	federationtest.SyncRelayMatrixNode(t, lower)
	endpoint := fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments?name=report.pdf", leaf.Project.ID, issue.UID)
	status, raw := relayDocbankRequest(t, leaf, http.MethodPost, endpoint, "report", "application/octet-stream")
	require.Equal(t, http.StatusOK, status, string(raw))
}

func TestRelayDocbankNewIssueAfterClaimRefreshTimeout(t *testing.T) {
	root, relay, leaf, _ := federationtest.NewRelayClaimChain(t)
	serveRelayDocbank(t, root, docbanktest.New(t))
	var calls atomic.Int32
	previous := *relay.Handler.Load()
	var delayed http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/lease") && calls.Add(1) == 1 {
			<-r.Context().Done()
			return
		}
		previous.ServeHTTP(w, r)
	})
	relay.Handler.Store(&delayed)
	issue, _, err := leaf.Store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: leaf.Project.ID, Author: leaf.Account, Title: "new issue"})
	require.NoError(t, err)
	endpoint := fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments?name=report.pdf", leaf.Project.ID, issue.UID)
	status, raw := relayDocbankRequest(t, leaf, http.MethodPost, endpoint, "report", "application/octet-stream")
	require.Equal(t, http.StatusOK, status, string(raw))
	require.GreaterOrEqual(t, calls.Load(), int32(2))
}
