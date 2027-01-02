package storetest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"uuid"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/docbank"
	"go.kenn.io/kata/internal/federation/federationtest"
	"go.kenn.io/kata/internal/metadata"
)

// Correct body headers and a matching local reference still cannot override
// the immutable version's catalog size at the origin.
func TestRelayDocbankContentRejectsCatalogSizeMismatch(t *testing.T) {
	root, _, leaf, issue := federationtest.NewRelayClaimChain(t)
	version := uuid.MustParse("6f1c2e8a-2222-4222-8222-222222222218")
	const data = "catalog fixture"
	sum := sha256.Sum256([]byte(data))
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "test-key" {
			http.Error(w, "fixture auth", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v1/versions/" + version.String() + "/content":
			w.Header().Set("X-Docbank-Blob-Hash", hex.EncodeToString(sum[:]))
			w.Header().Set("X-Docbank-Blob-Size", strconv.Itoa(len(data)))
			_, _ = io.WriteString(w, data)
		case "/api/v1/versions/" + version.String():
			_ = json.MarshalWrite(w, docbank.Version{ID: version, NodeID: 42, Size: int64(len(data) + 1)})
		case "/api/v1/nodes/42":
			_ = json.MarshalWrite(w, docbank.Node{ID: 42, Path: "/kata/file.pdf", Name: "file.pdf", Kind: "file", Size: int64(len(data) + 1), CurrentVersionID: version})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	server := daemon.NewServer(httpd.Config{DB: root.Store, FederationCredentials: root.Credentials, RootSigning: httpd.NewRootSigning(root.Signer), Auth: config.AuthConfig{Token: "bootstrap-test-token", RequireTokenIdentity: true}, Docbank: docbank.NewClient(upstream.URL, func() (string, error) { return "test-key", nil }), DocbankFolder: "/kata"})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	handler := server.Handler()
	root.Handler.Store(&handler)
	raw, err := json.Marshal(metadata.Attachment{Origin: root.Store.InstanceUID(), Name: "file.pdf", MediaType: "application/pdf", Size: int64(len(data)), DocbankVersion: version})
	require.NoError(t, err)
	_, err = leaf.Store.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: issueIDForRelayMatrix(t, leaf, issue.UID), Actor: leaf.Account, Patch: map[string]jsontext.Value{"attachment.catalog": raw}})
	require.NoError(t, err)
	status, raw := relayDocbankRequest(t, leaf, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments/catalog/content", leaf.Project.ID, issue.UID), "", "")
	require.Equal(t, http.StatusBadGateway, status, string(raw))
	require.NotContains(t, string(raw), data)
}

// Even when the origin substitutes same-sized bytes together with a matching
// replacement X-Docbank-Blob-Hash header, both the catalog checksum and the
// saved attachment checksum block delivery at every hop.
func TestRelayDocbankContentRejectsSameSizedSubstitutionWithMatchingHeader(t *testing.T) {
	const original = "original-payload"
	const forged = "replaced-payload"
	require.Equal(t, len(original), len(forged))
	origSum := sha256.Sum256([]byte(original))
	forgedSum := sha256.Sum256([]byte(forged))
	origHash := hex.EncodeToString(origSum[:])
	forgedHash := hex.EncodeToString(forgedSum[:])

	for _, tc := range []struct {
		name        string
		catalogHash string
		savedHash   string
	}{
		{"origin substitutes content against saved checksum", forgedHash, origHash},
		{"origin substitutes content against catalog checksum", origHash, origHash},
		{"origin substitutes content against catalog without saved checksum", origHash, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, _, leaf, issue := federationtest.NewRelayClaimChain(t)
			version := uuid.MustParse("6f1c2e8a-2222-4222-8222-222222222238")
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Api-Key") != "test-key" {
					http.Error(w, "fixture auth", http.StatusUnauthorized)
					return
				}
				switch r.URL.Path {
				case "/api/v1/versions/" + version.String() + "/content":
					w.Header().Set("X-Docbank-Blob-Hash", forgedHash)
					w.Header().Set("X-Docbank-Blob-Size", strconv.Itoa(len(forged)))
					_, _ = io.WriteString(w, forged)
				case "/api/v1/versions/" + version.String():
					_ = json.MarshalWrite(w, docbank.Version{ID: version, NodeID: 42, Size: int64(len(forged)), BlobHash: tc.catalogHash})
				case "/api/v1/nodes/42":
					_ = json.MarshalWrite(w, docbank.Node{ID: 42, Path: "/kata/file.pdf", Name: "file.pdf", Kind: "file", Size: int64(len(forged)), CurrentVersionID: version, BlobHash: tc.catalogHash})
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(upstream.Close)
			server := daemon.NewServer(httpd.Config{
				DB:                    root.Store,
				FederationCredentials: root.Credentials,
				RootSigning:           httpd.NewRootSigning(root.Signer),
				Auth:                  config.AuthConfig{Token: "bootstrap-test-token", RequireTokenIdentity: true},
				Docbank:               docbank.NewClient(upstream.URL, func() (string, error) { return "test-key", nil }),
				DocbankFolder:         "/kata",
			})
			t.Cleanup(func() { require.NoError(t, server.Close()) })
			handler := server.Handler()
			root.Handler.Store(&handler)

			raw, err := json.Marshal(metadata.Attachment{
				Origin:         root.Store.InstanceUID(),
				Name:           "file.pdf",
				MediaType:      "application/pdf",
				Size:           int64(len(original)),
				DocbankVersion: version,
				SHA256:         tc.savedHash,
			})
			require.NoError(t, err)
			_, err = leaf.Store.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{
				IssueID: issueIDForRelayMatrix(t, leaf, issue.UID),
				Actor:   leaf.Account,
				Patch:   map[string]jsontext.Value{"attachment.sub": raw},
			})
			require.NoError(t, err)

			status, body := relayDocbankRequest(t, leaf, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments/sub/content", leaf.Project.ID, issue.UID), "", "")
			require.Equal(t, http.StatusBadGateway, status, string(body))
			require.Contains(t, string(body), "attachment_content_invalid")
			require.NotContains(t, string(body), forged)
		})
	}
}
