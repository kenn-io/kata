package daemontest

import (
	"io"
	"net/http"
	"net/url"
	"testing"
	"uuid"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/docbank"
	"go.kenn.io/kata/internal/docbank/docbanktest"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/testenv"
)

// AttachmentEnv starts a daemon that stores attachments in a fake Docbank.
func AttachmentEnv(t *testing.T) (*testenv.Env, *docbanktest.Fake) {
	t.Helper()
	f := docbanktest.New(t)
	client := docbank.NewClient(f.Server.URL, func() (string, error) { return "test-key", nil })
	return testenv.New(t, func(cfg *httpd.Config) { cfg.Docbank = client; cfg.DocbankFolder = "/kata" }), f
}

// AttachmentUpload uploads data as name and returns the status and body.
func AttachmentUpload(t *testing.T, env *testenv.Env, endpoint, name string, data io.Reader, token ...string) (int, []byte) {
	t.Helper()
	return AttachmentUploadWithQuery(t, env, endpoint, url.Values{"name": {name}, "actor": {"operator"}}, data, token...)
}

// AttachmentUploadWithQuery uploads data with the given query and returns the
// status and body.
func AttachmentUploadWithQuery(t *testing.T, env *testenv.Env, endpoint string, query url.Values, data io.Reader, token ...string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), "POST", env.URL+endpoint+"?"+query.Encode(), data)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/octet-stream")
	if len(token) > 0 {
		req.Header.Set("Authorization", "Bearer "+token[0])
	}
	resp, err := env.HTTP.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, raw
}

// CloseAttachmentID is the ID of the attachment that close evidence tests use.
const CloseAttachmentID = "01K7E222222222222222222222"

// CloseAttachmentEntry returns the attachment that close evidence tests use.
func CloseAttachmentEntry() metadata.Attachment {
	return metadata.Attachment{Name: "final-report.pdf", MediaType: "application/pdf", Size: 12, DocbankVersion: uuid.MustParse(LinkVersion)}
}

// AttachmentCloseTestMessage is a close message long enough to be accepted.
const AttachmentCloseTestMessage = "Delivered the requested report and checked its final contents carefully."

// LinkVersion is the Docbank version that attachment tests link to.
const LinkVersion = "6f1c2e8a-2222-4222-8222-222222222222"
