package storetest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"testing"
	"uuid"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/docbank"
	"go.kenn.io/kata/internal/docbank/docbanktest"
	"go.kenn.io/kata/internal/federation/federationtest"
	"go.kenn.io/kata/internal/metadata"
)

// A reference and a matching upstream hash may still disagree on content size.
// Reject that disagreement before publishing response headers or any file bytes.
func TestRelayDocbankContentRejectsReferenceSizeMismatch(t *testing.T) {
	root, _, leaf, issue := federationtest.NewRelayClaimChain(t)
	vault := docbanktest.New(t)
	version := uuid.MustParse("6f1c2e8a-2222-4222-8222-222222222229")
	data := []byte("origin fixture")
	vault.Seed("/kata/reference.pdf", docbank.Node{ID: 42, Name: "reference.pdf", Kind: "file", CurrentVersionID: version}, map[uuid.UUID][]byte{version: data})
	serveRelayDocbank(t, root, vault)
	for _, size := range []int64{0, int64(len(data) - 1), int64(len(data) + 1)} {
		raw, err := json.Marshal(metadata.Attachment{Origin: root.Store.InstanceUID(), Name: "reference.pdf", MediaType: "application/pdf", Size: size, DocbankVersion: version})
		require.NoError(t, err)
		_, err = leaf.Store.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: issueIDForRelayMatrix(t, leaf, issue.UID), Actor: leaf.Account, Patch: map[string]jsontext.Value{"attachment.size": raw}})
		require.NoError(t, err)
		endpoint := fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments/size/content", leaf.Project.ID, issue.UID)
		status, raw := relayDocbankRequest(t, leaf, http.MethodGet, endpoint, "", "")
		require.Equal(t, http.StatusBadGateway, status, string(raw))
		require.NotContains(t, string(raw), string(data))
	}
}

// Linking a shared Docbank file saves its checksum on the issue reference, so
// a later same-sized substitution at the origin is rejected even when the
// origin sends a matching replacement checksum header.
func TestRelayDocbankLinkSavesChecksumAndRejectsSameSizedSubstitution(t *testing.T) {
	root, _, leaf, issue := federationtest.NewRelayClaimChain(t)
	vault := docbanktest.New(t)
	version := uuid.MustParse("6f1c2e8a-2222-4222-8222-222222222249")
	original := []byte("original bytes")
	replacement := []byte("replaced bytes")
	require.Equal(t, len(original), len(replacement))
	origSum := sha256.Sum256(original)

	vault.Seed("/kata/linked.pdf", docbank.Node{ID: 42, Name: "linked.pdf", Kind: "file", CurrentVersionID: version}, map[uuid.UUID][]byte{version: original})
	serveRelayDocbank(t, root, vault)

	linkEndpoint := fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments/links", leaf.Project.ID, issue.UID)
	status, raw := relayDocbankRequest(t, leaf, http.MethodPost, linkEndpoint, `{"path":"/kata/linked.pdf"}`, "application/json")
	require.Equal(t, http.StatusOK, status, string(raw))
	var linked api.AddAttachmentResponseBody
	require.NoError(t, json.Unmarshal(raw, &linked))
	require.Equal(t, hex.EncodeToString(origSum[:]), linked.Attachment.SHA256)

	contentEndpoint := fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments/%s/content", leaf.Project.ID, issue.UID, linked.ID)
	status, body := relayDocbankRequest(t, leaf, http.MethodGet, contentEndpoint, "", "")
	require.Equal(t, http.StatusOK, status, string(body))
	require.Equal(t, string(original), string(body))

	// Substitute same-sized bytes and matching catalog/content checksum at origin.
	vault.Seed("/kata/linked.pdf", docbank.Node{ID: 42, Name: "linked.pdf", Kind: "file", CurrentVersionID: version}, map[uuid.UUID][]byte{version: replacement})
	status, body = relayDocbankRequest(t, leaf, http.MethodGet, contentEndpoint, "", "")
	require.Equal(t, http.StatusBadGateway, status, string(body))
	require.Contains(t, string(body), "attachment_content_invalid")
	require.NotContains(t, string(body), string(replacement))
}
