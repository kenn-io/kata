package endtoend

import (
	"encoding/json"
	"encoding/json/jsontext"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/docbank"
	"go.kenn.io/kata/internal/docbank/docbanktest"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/testenv"
)

func attachmentCLIEnv(t *testing.T) (*testenv.Env, *docbanktest.Fake, string) {
	t.Helper()
	t.Setenv("KATA_AUTHOR", "operator")
	f := docbanktest.New(t)
	c := docbank.NewClient(f.Server.URL, func() (string, error) { return "test-key", nil })
	env := testenv.New(t, func(cfg *httpd.Config) { cfg.Docbank = c })
	p, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	iss, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: p.ID, Title: "Attachments", Author: "operator"})
	require.NoError(t, err)
	return env, f, iss.ShortID
}
func TestAttachmentCLIWorkflow(t *testing.T) {
	env, _, ref := attachmentCLIEnv(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "screen.png")
	require.NoError(t, os.WriteFile(file, []byte("sample bytes"), 0600))
	out, err := clitest.ExecuteAttachmentCLIWithRootFlags(t, env.URL, []string{"--agent"}, "add", ref, file)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(out, "OK docbank-attachments-add count=1\n"))
	require.Contains(t, out, "attachment_id=")
	out, err = clitest.ExecuteAttachmentCLI(t, env.URL, "add", ref, file, file, "--json")
	require.NoError(t, err)
	var added struct {
		Results []struct {
			ID string `json:"attachment_id"`
		} `json:"results"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &added))
	require.Len(t, added.Results, 2)
	id := added.Results[0].ID
	other := added.Results[1].ID
	p, err := env.DB.ProjectByName(t.Context(), "spoke-project")
	require.NoError(t, err)
	iss, err := env.DB.IssueByShortID(t.Context(), p.ID, ref, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, err = env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: iss.ID, Actor: "operator", Patch: map[string]jsontext.Value{"attachment.x": jsontext.Value(`"junk"`), "work.branch": jsontext.Value(`"feature"`)}})
	require.NoError(t, err)
	out, err = clitest.ExecuteAttachmentCLI(t, env.URL, "ls", ref)
	require.NoError(t, err)
	require.Contains(t, out, "screen.png")
	require.NotContains(t, out, "junk")
	out, err = clitest.ExecuteAttachmentCLIWithRootFlags(t, env.URL, []string{"--agent"}, "ls", ref)
	require.NoError(t, err)
	require.Contains(t, out, "count=3")
	out, err = clitest.ExecuteAttachmentCLI(t, env.URL, "ls", ref, "--json")
	require.NoError(t, err)
	var listed struct {
		Attachments map[string]metadata.Attachment `json:"attachments"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &listed))
	require.Len(t, listed.Attachments, 3)
	require.NotContains(t, out, "junk")
	suffix := id[len(id)-8:]
	dest := filepath.Join(dir, "download.png")
	_, err = clitest.ExecuteAttachmentCLI(t, env.URL, "get", ref, suffix, "-o", dest)
	require.NoError(t, err)
	b, err := os.ReadFile(dest) //nolint:gosec // Destination is inside t.TempDir.
	require.NoError(t, err)
	require.Equal(t, "sample bytes", string(b))
	require.NoError(t, os.WriteFile(dest, []byte("existing"), 0600))
	_, err = clitest.ExecuteAttachmentCLI(t, env.URL, "get", ref, suffix, "-o", dest)
	require.Error(t, err)
	b, err = os.ReadFile(dest) //nolint:gosec // Destination is inside t.TempDir.
	require.NoError(t, err)
	require.Equal(t, "existing", string(b))
	_, err = clitest.ExecuteAttachmentCLI(t, env.URL, "get", ref, suffix, "-o", dest, "--force")
	require.NoError(t, err)
	b, err = os.ReadFile(dest) //nolint:gosec // Destination is inside t.TempDir.
	require.NoError(t, err)
	require.Equal(t, "sample bytes", string(b))
	_, err = clitest.ExecuteAttachmentCLI(t, env.URL, "rm", ref, suffix, "--json")
	require.NoError(t, err)
	out, err = clitest.ExecuteAttachmentCLI(t, env.URL, "ls", ref, "--json")
	require.NoError(t, err)
	listed.Attachments = nil
	require.NoError(t, json.Unmarshal([]byte(out), &listed))
	require.Len(t, listed.Attachments, 2)
	require.Contains(t, listed.Attachments, other)
	for key := range listed.Attachments {
		_, err = clitest.ExecuteAttachmentCLI(t, env.URL, "rm", ref, key)
		require.NoError(t, err)
	}
	iss, err = env.DB.IssueByID(t.Context(), iss.ID)
	require.NoError(t, err)
	require.JSONEq(t, `{"attachment.x":"junk","work.branch":"feature"}`, string(iss.Metadata))
}
