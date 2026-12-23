package issuecmd

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/metadata"
)

const cliLinkVersion = "6f1c2e8a-2222-4222-8222-222222222222"
const cliOldLinkVersion = "6f1c2e8a-2222-4222-8222-222222222223"

// respondAttachments accepts uploads and links to abc4.
func respondAttachments(d *clitest.FakeDaemon) (upload, link string) {
	upload = fakeIssuePathIn(fakeProjectID, "abc4") + "/attachments"
	link = upload + "/links"
	saved := api.AddAttachmentResponse{Body: api.AddAttachmentResponseBody{ID: "01ATTACHMENT", Attachment: metadata.Attachment{
		Name: "report.pdf", MediaType: "application/pdf", Size: 7, DocbankVersion: uuid.MustParse(cliLinkVersion),
	}}}
	d.Respond("POST "+upload, saved)
	d.Respond("POST "+link, saved)
	return upload, link
}

func TestAttachmentLinkCLI(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want api.LinkAttachmentInput
	}{
		{"path", []string{"/reports/report.pdf"}, api.LinkAttachmentInput{Path: new("/reports/report.pdf"), Actor: "worker"}},
		{"node at a version", []string{"42", "--version", cliOldLinkVersion}, api.LinkAttachmentInput{NodeID: new(int64(42)), VersionID: new(uuid.MustParse(cliOldLinkVersion)), Actor: "worker"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			_, link := respondAttachments(d)
			assert.Equal(t, "OK docbank-attachments-link attachment_id=01ATTACHMENT name=report.pdf media_type=application/pdf size=7\n",
				d.Output(append([]string{"--agent", "--as", "worker", "docbank", "attachments", "link", "abc4"}, tc.args...)...))
			var sent api.LinkAttachmentInput
			d.Request("POST", link).Decode(t, &sent)
			assert.Equal(t, tc.want, sent)
		})
	}
	d := newBoundFakeDaemon(t)
	respondAttachments(d)
	var linked api.AddAttachmentResponseBody
	require.NoError(t, json.Unmarshal([]byte(d.Output("--json", "docbank", "attachments", "link", "abc4", "42")), &linked))
	assert.Equal(t, "01ATTACHMENT", linked.ID)
	assert.Equal(t, cliLinkVersion, linked.Attachment.DocbankVersion.String())
}

func TestAttachmentCLIReuseAPIVersion(t *testing.T) {
	for _, tc := range []struct {
		name, version, floor string
		args                 []string
	}{
		{"link", "0.37.0", "0.38.0", []string{"link", "abc4", "42"}},
		{"link reuse unsupported", "0.38.0", "0.39.0", []string{"link", "abc4", "42", "--reuse-existing"}},
		{"link reuse supported", "0.39.0", "", []string{"link", "abc4", "42", "--reuse-existing"}},
		{"add reuse unsupported", "0.46.0", "0.47.0", []string{"add", "abc4", "upload.txt", "--reuse-existing"}},
		{"add reuse supported", "0.47.0", "", []string{"add", "abc4", "upload.txt", "--reuse-existing"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t, withAPIVersion(tc.version))
			upload, link := respondAttachments(d)
			require.NoError(t, os.WriteFile(filepath.Join(d.Dir, "upload.txt"), []byte("upload bytes"), 0o600))
			_, _, err := d.Run(append([]string{"--as", "worker", "docbank", "attachments"}, tc.args...)...)
			if tc.floor != "" {
				require.ErrorContains(t, err, "requires daemon API "+tc.floor+" or newer")
				assert.Empty(t, d.Requests("POST", upload))
				assert.Empty(t, d.Requests("POST", link))
				return
			}
			require.NoError(t, err)
			if tc.args[0] == "add" {
				sent := d.Request("POST", upload)
				assert.Equal(t, url.Values{"name": {"upload.txt"}, "actor": {"worker"}, "reuse_existing": {"true"}}, sent.Query)
				assert.Equal(t, "upload bytes", string(sent.Body))
				return
			}
			var sent api.LinkAttachmentInput
			d.Request("POST", link).Decode(t, &sent)
			assert.True(t, sent.ReuseExisting)
		})
	}
}

func TestAttachmentLinkCLIInvalidSelector(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { requests++; http.Error(w, "unexpected", 500) }))
	defer server.Close()
	for _, selector := range []string{"report.pdf", "0"} {
		t.Run(selector, func(t *testing.T) {
			_, err := executeAttachmentCLI(t, server.URL, "link", "abc4", selector)
			require.ErrorContains(t, err, "Docbank file must be a positive node ID or an absolute path")
			require.Zero(t, requests)
		})
	}
}

func TestAttachmentReuseCLIReportsAnUnreadableReference(t *testing.T) {
	d := newBoundFakeDaemon(t)
	d.RespondStatus("POST "+fakeIssuePathIn(fakeProjectID, "abc4")+"/attachments", http.StatusBadRequest,
		fakeError(http.StatusBadRequest, "attachment_invalid", "attachment BAD1 cannot be read"))
	require.NoError(t, os.WriteFile(filepath.Join(d.Dir, "report.pdf"), []byte("sample bytes"), 0o600))
	_, _, err := d.Run("docbank", "attachments", "add", "abc4", "report.pdf", "--reuse-existing")
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Equal(t, http.StatusBadRequest, ce.HTTPStatus)
	assert.Contains(t, ce.Message, "BAD1")
}

func TestAttachmentRemoveAcceptsAnUnreadableReference(t *testing.T) {
	d := newBoundFakeDaemon(t)
	respondShow(d, fakeShow(fakeStoredIssue("abc4", "Attachments", func(i *db.Issue) { i.Metadata = `{"attachment.BAD1":"junk"}` })))
	respondMetaPatch(d)
	d.Output("docbank", "attachments", "rm", "abc4", "BAD1")
	var sent api.PatchIssueMetadataRequest
	d.Request("POST", fakeIssuePathIn(fakeProjectID, "abc4")+"/metadata").Decode(t, &sent.Body)
	assert.Equal(t, api.JSONRawMap{"attachment.BAD1": []byte("null")}, sent.Body.Patch)
}
