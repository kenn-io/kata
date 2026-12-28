package attachmentapi_test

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
	"strconv"
	"sync/atomic"
	"testing"
	"uuid"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/docbank"
	"go.kenn.io/kata/internal/docbank/docbanktest"
	"go.kenn.io/kata/internal/testenv"
)

type unavailableFormerOriginStore struct{ db.Storage }

func (s unavailableFormerOriginStore) FormerInstanceUIDs(context.Context) ([]string, error) {
	return nil, errors.New("synthetic former origin read failure")
}

func TestLegacyAttachmentReadDoesNotRequireFormerOrigins(t *testing.T) {
	for _, state := range []string{"none", "enabled", "disabled"} {
		t.Run(state, func(t *testing.T) {
			vault := docbanktest.New(t)
			version := uuid.MustParse(daemontest.LinkVersion)
			vault.Seed("/kata/file.pdf", docbank.Node{ID: 42, Name: "file.pdf", Kind: "file", CurrentVersionID: version}, map[uuid.UUID][]byte{version: []byte("fixture")})
			env := testenv.New(t, func(cfg *httpd.Config) {
				cfg.DB = unavailableFormerOriginStore{Storage: cfg.DB}
				cfg.Docbank = docbank.NewClient(vault.Server.URL, func() (string, error) { return "test-key", nil })
			})
			project, issue := daemontest.SeedProjectAndIssue(t, env)
			_, err := env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "operator", Patch: map[string]jsontext.Value{"attachment.file": []byte(`{"name":"file.pdf","media_type":"application/pdf","size":7,"docbank_version":"` + daemontest.LinkVersion + `"}`)}})
			require.NoError(t, err)
			if state != "none" {
				_, err := env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 1, HubProjectUID: project.UID, Enabled: state == "enabled"})
				require.NoError(t, err)
			}
			status, body := env.Get(t, fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments/file/content", project.ID, issue.UID))
			require.Equal(t, http.StatusOK, status, string(body))
			require.Equal(t, "fixture", string(body))
		})
	}
}

// An origin-marked attachment served from this daemon's own Docbank must prove
// both the saved size and saved checksum, rejecting same-sized substitutions
// even when Docbank sends a matching replacement checksum header.
func TestOriginAttachmentReadVerifiesSavedSizeAndChecksum(t *testing.T) {
	originalSum := sha256.Sum256([]byte("fixture"))
	otherSum := sha256.Sum256([]byte("changed"))
	for _, tc := range []struct {
		name   string
		size   int
		sha256 string
		status int
	}{
		{"matching size and checksum", 7, hex.EncodeToString(originalSum[:]), http.StatusOK},
		{"matching size without checksum", 7, "", http.StatusOK},
		{"size mismatch", 999, hex.EncodeToString(originalSum[:]), http.StatusBadGateway},
		{"same-sized checksum mismatch", 7, hex.EncodeToString(otherSum[:]), http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vault := docbanktest.New(t)
			version := uuid.MustParse(daemontest.LinkVersion)
			vault.Seed("/kata/file.pdf", docbank.Node{ID: 42, Name: "file.pdf", Kind: "file", CurrentVersionID: version}, map[uuid.UUID][]byte{version: []byte("fixture")})
			env := testenv.New(t, func(cfg *httpd.Config) {
				cfg.Docbank = docbank.NewClient(vault.Server.URL, func() (string, error) { return "test-key", nil })
			})
			project, issue := daemontest.SeedProjectAndIssue(t, env)
			shaField := ""
			if tc.sha256 != "" {
				shaField = fmt.Sprintf(`,"sha256":%q`, tc.sha256)
			}
			reference := fmt.Sprintf(`{"origin":%q,"name":"file.pdf","media_type":"application/pdf","size":%d,"docbank_version":%q%s}`, env.DB.InstanceUID(), tc.size, daemontest.LinkVersion, shaField)
			_, err := env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "operator", Patch: map[string]jsontext.Value{"attachment.file": []byte(reference)}})
			require.NoError(t, err)
			status, body := env.Get(t, fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments/file/content", project.ID, issue.UID))
			require.Equal(t, tc.status, status, string(body))
			if tc.status == http.StatusOK {
				require.Equal(t, "fixture", string(body))
			} else {
				require.Contains(t, string(body), "attachment_content_invalid")
			}
		})
	}
}

// Nonfederated attachments with a saved checksum must verify authoritative
// version length and streaming checksum (rejecting understated upstream
// lengths), while preserving editable reference metadata.
func TestNonfederatedChecksumReadRejectsUnderstatedLength(t *testing.T) {
	const full = "full-file-content"
	sum := sha256.Sum256([]byte(full))
	fullHash := hex.EncodeToString(sum[:])
	version := uuid.MustParse(daemontest.LinkVersion)

	for _, tc := range []struct {
		name         string
		reportedSize int
		body         string
		metaSize     int
		wantStatus   int
	}{
		{"understated prefix rejected", 4, "evil", len(full), http.StatusBadGateway},
		{"matching authoritative version preserves edited metadata size", len(full), full, 999, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/versions/" + version.String():
					_ = json.MarshalWrite(w, docbank.Version{ID: version, NodeID: 42, Size: int64(len(full)), BlobHash: fullHash})
				case "/api/v1/versions/" + version.String() + "/content":
					w.Header().Set("X-Docbank-Blob-Hash", fullHash)
					w.Header().Set("X-Docbank-Blob-Size", strconv.Itoa(tc.reportedSize))
					_, _ = io.WriteString(w, tc.body)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(upstream.Close)

			env := testenv.New(t, func(cfg *httpd.Config) {
				cfg.Docbank = docbank.NewClient(upstream.URL, func() (string, error) { return "test-key", nil })
			})
			project, issue := daemontest.SeedProjectAndIssue(t, env)
			ref := fmt.Sprintf(`{"name":"file.pdf","media_type":"application/pdf","size":%d,"docbank_version":%q,"sha256":%q}`, tc.metaSize, version.String(), fullHash)
			_, err := env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{
				IssueID: issue.ID, Actor: "operator", Patch: map[string]jsontext.Value{"attachment.nonfed": []byte(ref)},
			})
			require.NoError(t, err)

			status, body := env.Get(t, fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments/nonfed/content", project.ID, issue.UID))
			require.Equal(t, tc.wantStatus, status, string(body))
			if tc.wantStatus == http.StatusOK {
				require.Equal(t, full, string(body))
			} else {
				require.Contains(t, string(body), "attachment_content_invalid")
				require.NotContains(t, string(body), "evil")
			}
		})
	}
}

// New Docbank links must persist a verified checksum, falling back from node
// metadata to version metadata to verified content, and rejecting unverifiable
// targets.
func TestLinkAttachmentRequiresVerifiedChecksum(t *testing.T) {
	const data = "linked-document"
	sum := sha256.Sum256([]byte(data))
	wantHash := hex.EncodeToString(sum[:])
	version := uuid.MustParse(daemontest.LinkVersion)

	for _, tc := range []struct {
		name        string
		nodeHash    string
		versionHash string
		contentHash string
		wantStatus  int
	}{
		{"falls back to version blob_hash", "", wantHash, "", http.StatusOK},
		{"falls back to verified content", "", "", wantHash, http.StatusOK},
		{"rejects unverifiable link", "", "", "", http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var contentCalls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/path":
					_ = json.MarshalWrite(w, docbank.Node{ID: 42, Path: "/kata/file.pdf", Name: "file.pdf", Kind: "file", Size: int64(len(data)), CurrentVersionID: version, BlobHash: tc.nodeHash})
				case "/api/v1/versions/" + version.String():
					_ = json.MarshalWrite(w, docbank.Version{ID: version, NodeID: 42, Size: int64(len(data)), BlobHash: tc.versionHash})
				case "/api/v1/versions/" + version.String() + "/content":
					contentCalls.Add(1)
					if tc.contentHash != "" {
						w.Header().Set("X-Docbank-Blob-Hash", tc.contentHash)
						w.Header().Set("X-Docbank-Blob-Size", strconv.Itoa(len(data)))
					}
					_, _ = io.WriteString(w, data)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(upstream.Close)

			env := testenv.New(t, func(cfg *httpd.Config) {
				cfg.Docbank = docbank.NewClient(upstream.URL, func() (string, error) { return "test-key", nil })
				cfg.DocbankFolder = "/kata"
			})
			project, issue := daemontest.SeedProjectAndIssue(t, env)

			resp, body := daemontest.EnvDoRaw(t, env, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments/links", project.ID, issue.UID), map[string]any{
				"actor": "operator",
				"path":  "/kata/file.pdf",
			}, nil)
			require.Equal(t, tc.wantStatus, resp.StatusCode, string(body))
			if tc.versionHash != "" {
				require.Zero(t, contentCalls.Load(), "version blob_hash lookup should not fetch content")
			}
			if tc.wantStatus == http.StatusOK {
				var resp api.AddAttachmentResponseBody
				require.NoError(t, json.Unmarshal(body, &resp))
				require.Equal(t, wantHash, resp.Attachment.SHA256)
			} else {
				require.Contains(t, string(body), "attachment_content_invalid")
			}
		})
	}
}
