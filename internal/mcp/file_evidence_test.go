package mcpserver

import (
	"bytes"
	"encoding/base64"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/fileevidence"
	kataclient "go.kenn.io/kata/pkg/client"
)

func TestFileEvidenceMCPConversion(t *testing.T) {
	input := Evidence{Type: "file", File: &fileevidence.Reference{Source: "notes", Path: "report.md"}}
	got, err := (toolHandlers{}).convertEvidence(t.Context(), ProjectIdentity{}, input)
	require.NoError(t, err)
	raw, err := json.Marshal(got)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"file"`)
	require.Contains(t, string(raw), `"report.md"`)
	input.File.Path = "../report.md"
	_, err = (toolHandlers{}).convertEvidence(t.Context(), ProjectIdentity{}, input)
	require.Error(t, err)
}

type labeledEvidenceTransport struct {
	next  http.RoundTripper
	label string
}

func (t labeledEvidenceTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("X-Test-Client", t.label)
	return t.next.RoundTrip(req)
}

func TestFileEvidenceMCPUsesLongOperationTransport(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "empty.md"), nil, 0600))
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "fixture.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Author: "worker", Title: "File proof"})
	require.NoError(t, err)
	server := daemon.NewServer(daemon.ServerConfig{DB: store, FileEvidence: fileevidence.Config{Sources: map[string]fileevidence.Source{"notes": {Root: root, SHA256: true}}}})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	type call struct{ path, client string }
	calls := make(chan call, 32)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls <- call{r.URL.Path, r.Header.Get("X-Test-Client")}
		server.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(httpServer.Close)
	shortHTTP := *httpServer.Client()
	shortHTTP.Transport = labeledEvidenceTransport{next: httpServer.Client().Transport, label: "short"}
	longHTTP := *httpServer.Client()
	longHTTP.Transport = labeledEvidenceTransport{next: httpServer.Client().Transport, label: "long"}
	short, err := kataclient.NewWithHTTPClient(httpServer.URL, &shortHTTP)
	require.NoError(t, err)
	long, err := kataclient.NewWithHTTPClient(httpServer.URL, &longHTTP)
	require.NoError(t, err)
	session := connectTestServerWithOptionsAsProvided(t, Options{Client: short, LongRunningClient: long, ProjectID: project.ID, ProjectName: project.Name, Actor: "worker", Version: "test-version"})
	closed, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_close", Arguments: map[string]any{"ref": issue.ShortID, "reason": "done", "message": "Completed the requested change and retained its full file evidence.", "evidence": []any{map[string]any{"type": "file", "file": map[string]any{"source": "notes", "path": "empty.md"}}}}})
	require.NoError(t, err)
	require.False(t, closed.IsError, closed.Content)
	read, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_file_evidence", Arguments: map[string]any{"ref": issue.ShortID, "content": true}})
	require.NoError(t, err)
	require.False(t, read.IsError, read.Content)
	raw, err := json.Marshal(read.StructuredContent)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"content":""`)
	require.Contains(t, string(raw), `"unchanged"`)
	shown, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_show", Arguments: map[string]any{"ref": issue.ShortID}})
	require.NoError(t, err)
	require.False(t, shown.IsError, shown.Content)
	raw, err = json.Marshal(shown.StructuredContent)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"sha256"`)
	require.Contains(t, string(raw), `"close_event_uid"`)
	seen := map[string]string{}
	for len(calls) > 0 {
		c := <-calls
		if strings.HasSuffix(c.path, "/actions/close") {
			seen["close"] = c.client
		}
		if strings.HasSuffix(c.path, "/file-evidence") {
			seen["file"] = c.client
		}
		if strings.HasSuffix(c.path, "/issues/"+issue.ShortID) {
			seen["show"] = c.client
		}
	}
	require.Equal(t, "long", seen["close"])
	require.Equal(t, "long", seen["file"])
	require.Equal(t, "short", seen["show"])
}

func TestFileEvidenceMCPMaximumContent(t *testing.T) {
	root := t.TempDir()
	want := bytes.Repeat([]byte{0xff}, fileevidence.MaxBytes)
	require.NoError(t, os.WriteFile(filepath.Join(root, "large.bin"), want, 0600))
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "fixture.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Author: "worker", Title: "Large file proof"})
	require.NoError(t, err)
	cfg := fileevidence.Config{Sources: map[string]fileevidence.Source{"notes": {Root: root, SHA256: true}}}
	ref, err := cfg.Capture(t.Context(), fileevidence.Reference{Source: "notes", Path: "large.bin"}, store.InstanceUID())
	require.NoError(t, err)
	_, _, _, err = store.CloseIssueGuarded(t.Context(), db.CloseIssueParams{IssueID: issue.ID, ExpectedProjectID: project.ID, Actor: "worker", Reason: "done", Message: "Completed the requested change and retained its complete large file.", Evidence: []db.Evidence{{Type: "file", File: &ref}}})
	require.NoError(t, err)
	server := daemon.NewServer(daemon.ServerConfig{DB: store, FileEvidence: cfg})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)
	client, err := kataclient.NewWithHTTPClient(httpServer.URL, httpServer.Client())
	require.NoError(t, err)
	session := connectTestServerWithOptionsAsProvided(t, Options{Client: client, ProjectID: project.ID, ProjectName: project.Name, Actor: "worker", Version: "test-version"})
	read, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_file_evidence", Arguments: map[string]any{"ref": issue.ShortID, "content": true}})
	require.NoError(t, err)
	require.False(t, read.IsError, "a maximum-sized file must fit the MCP response")
	fields, ok := read.StructuredContent.(map[string]any)
	require.True(t, ok)
	content, ok := fields["content"].(string)
	require.True(t, ok)
	got, err := base64.StdEncoding.DecodeString(content)
	require.NoError(t, err)
	require.True(t, bytes.Equal(want, got), "complete raw bytes must survive MCP transport")
}
