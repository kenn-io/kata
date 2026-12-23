package issuecmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/db"
)

func TestCloseSendsFileAndVerdictEvidence(t *testing.T) {
	file := func(path string) api.Evidence {
		return api.Evidence{Type: api.EvidenceFile, File: &db.FileEvidenceRef{Source: "docs", Path: path}}
	}
	for _, tc := range []struct {
		name string
		args []string
		want []api.Evidence
	}{
		{"files with a comma", []string{"--done", "--file", "docs:restore, verify.md", "--file", "docs:index.md"}, []api.Evidence{file("restore, verify.md"), file("index.md")}},
		{"confirmed", []string{"--done", "--confirmed", "c:abc123"}, []api.Evidence{{Type: api.EvidenceConfirmed, Comment: "c:abc123"}}},
		{"refuted", []string{"--wontfix", "--refuted", "c:abc123"}, []api.Evidence{{Type: api.EvidenceRefuted, Comment: "c:abc123"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			d.Respond("POST "+closePath, fakeClosed(t))
			d.Output(append([]string{"close", "abc4", "-m", attachmentCloseMessage}, tc.args...)...)
			assert.Equal(t, tc.want, sentClose(t, d).Evidence)
		})
	}
}

func TestCloseRejectsBadFileEvidenceBeforeAnyRequest(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--file", "docs:../outside.md"}, "canonical portable relative path"},
		{[]string{"--file", "docs:index.md", "--evidence", "file:docs:index.md"}, "duplicate evidence"},
	} {
		_, _, err := clitest.NewFakeDaemon(t).Run(append([]string{"close", "abc4", "--done", "-m", attachmentCloseMessage}, tc.args...)...)
		require.ErrorContains(t, err, tc.want)
	}
}

func TestCloseAgentEvidenceSummaries(t *testing.T) {
	d := newBoundFakeDaemon(t)
	d.Respond("POST "+closePath, fakeClosed(t,
		api.Evidence{Type: api.EvidenceConfirmed, Comment: fakeCommentUID},
		api.Evidence{Type: api.EvidenceRefuted, Comment: fakeCommentUID},
		api.Evidence{Type: api.EvidenceTest, Command: "true"},
		api.Evidence{Type: api.EvidenceFile, File: &db.FileEvidenceRef{Source: "logs", Path: "gauge.txt", SHA256: strings.Repeat("a", 64)}},
	))
	assert.Equal(t, []string{
		"Evidence: confirmed:" + fakeCommentUID, "Evidence: refuted:" + fakeCommentUID, "Evidence: test:true", "Evidence: file:logs:gauge.txt",
	}, clitest.CloseEvidenceLines(d.Output("--agent", "close", "abc4", "--done", "-m", attachmentCloseMessage, "--test", "true")))
}

func TestAgentEvidenceSummariesUseVisibleEventOnly(t *testing.T) {
	var m cli.AgentIssueMutation
	require.Empty(t, cli.AgentEvidenceSummaries(m))
	m.Event = &struct {
		Payload string `json:"payload"`
	}{Payload: `{"evidence":[{"type":"confirmed"},{"type":"refuted","comment":""},{"type":"file"},{"type":"file","file":{"source":"logs"}},{"type":"test","command":"true"}]}`}
	require.Equal(t, []string{"test:true"}, cli.AgentEvidenceSummaries(m))
}
