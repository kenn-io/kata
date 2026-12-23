package issuecmd

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/transcript"
)

// transcriptSettings gives the test its own configuration file, or none, and a
// session that the environment names.
func transcriptSettings(t *testing.T, text string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	clearTranscriptEnv(t)
	t.Setenv("KATA_TRANSCRIPT_AGENT", "codex")
	t.Setenv("KATA_TRANSCRIPT_SESSION_ID", transcriptSessionOne)
	if text != "" {
		require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(text), 0o600))
	}
}

// newTranscriptFakeDaemon knows abc4, which is in the project with an ID, and
// accepts a close of it.
func newTranscriptFakeDaemon(t *testing.T, projectID int64) *clitest.FakeDaemon {
	t.Helper()
	d := newVersionedFakeDaemon(t, "999.0.0")
	issue := fakeIssue("abc4", "Complete example work", func(i *api.IssueOut) { i.ProjectID = projectID })
	d.Respond("GET "+fakeIssuePath("abc4", ""), fakeShow(issue))
	d.Respond("POST "+closePath, fakeClosed(t))
	return d
}

var closeTranscriptArgs = []string{"close", "abc4", "--done", "-m", closeMessage, "--test", "go test ./internal/example"}

func sessionOne(url string) *transcript.Transcript {
	return &transcript.Transcript{Agent: "codex", SessionID: transcriptSessionOne, URL: url}
}

func TestCloseTranscriptSettings(t *testing.T) {
	const global = "[close.transcript]\n"
	const project = "[close.transcript.project.example-project]\n"
	const link = "/sessions/codex/" + transcriptSessionOne
	for _, tc := range []struct {
		name, config string
		environment  string
		want         *transcript.Transcript
		warning      string
	}{
		{"nothing set", "", "", nil, ""},
		{"environment without a file", "", "true", sessionOne(""), ""},
		{"global", global + "enabled=true\nagentsview_url=\"https://default.example/archive/\"\n", "", sessionOne("https://default.example/archive" + link), ""},
		{"project auto under global false", project + "enabled=\"auto\"\n", "", sessionOne(""), ""},
		{"project auto under global auto", global + "enabled=\"auto\"\n" + project + "enabled=\"auto\"\n", "", sessionOne(""), ""},
		{"project false under global auto", global + "enabled=\"auto\"\n" + project + "enabled=false\n", "", nil, ""},
		{"project true under global false", global + "enabled=false\n" + project + "enabled=true\n", "", sessionOne(""), ""},
		{"project false under global true", global + "enabled=true\nagentsview_url=\"https://default.example\"\n" + project + "enabled=false\n", "", nil, ""},
		{"project without a link", global + "enabled=true\nagentsview_url=\"https://default.example\"\n" + project + "agentsview_url=\"\"\n", "", sessionOne(""), ""},
		{
			"project with a bad link", global + "enabled=true\nagentsview_url=\"https://default.example\"\n" + project + "agentsview_url=\"https://user:secret@team.example\"\n", "",
			sessionOne(""), "close: transcript: AgentsView URL invalid; attaching the session identifier only\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newTranscriptFakeDaemon(t, fakeProjectID)
			transcriptSettings(t, tc.config)
			t.Setenv("KATA_CLOSE_TRANSCRIPT_ENABLED", tc.environment)
			_, stderr, err := d.Run(closeTranscriptArgs...)
			require.NoError(t, err)
			assert.Equal(t, tc.want, sentClose(t, d).Transcript)
			assert.Equal(t, tc.warning, stderr)
		})
	}
}

// The settings of the project that the issue is in now decide, however the
// command names the issue.
func TestCloseTranscriptProjectSelection(t *testing.T) {
	const text = `[close.transcript]
enabled=true
agentsview_url="https://default.example"
[close.transcript.project.example-project]
agentsview_url="https://workspace.example"
[close.transcript.project.team-project]
agentsview_url="https://team.example/archive"
`
	uid := "01HZNQ7VFPK1XGD8R5MABCD4EX"
	for _, tc := range []struct {
		name         string
		scope        []string
		ref, pathRef string
		pathProject  int64
		issueProject int64
	}{
		{"workspace", nil, "abc4", "abc4", fakeProjectID, fakeProjectID},
		{"flag", []string{"--project", otherProjectName}, "abc4", "abc4", otherProjectID, otherProjectID},
		{"qualified", []string{"--project", fakeProjectName}, otherProjectName + "#abc4", "abc4", otherProjectID, otherProjectID},
		{"moved", nil, fakeProjectName + "#abc4", "abc4", fakeProjectID, otherProjectID},
		{"UID", nil, uid, uid, fakeProjectID, fakeProjectID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newVersionedFakeDaemon(t, "999.0.0")
			respondOtherProject(d)
			path := "/api/v1/projects/" + clitest.Itoa(tc.pathProject) + "/issues/" + tc.pathRef
			d.Respond("GET "+path, fakeShow(fakeIssue("abc4", "Complete project work", func(i *api.IssueOut) { i.ProjectID = tc.issueProject })))
			d.Respond("POST "+path+"/actions/close", fakeClosed(t))
			transcriptSettings(t, text)
			_, stderr, err := d.Run(append(tc.scope, "close", tc.ref, "--done", "-m", closeMessage, "--test", "true")...)
			require.NoError(t, err)
			assert.Empty(t, stderr)
			var got api.CloseActionRequestBody
			d.Request(http.MethodPost, path+"/actions/close").Decode(t, &got)
			base := "https://workspace.example"
			if tc.issueProject == otherProjectID {
				base = "https://team.example/archive"
			}
			assert.Equal(t, sessionOne(base+"/sessions/codex/"+transcriptSessionOne), got.Transcript)
			assert.Equal(t, &api.TranscriptSelection{ProjectID: tc.issueProject, Record: true}, got.TranscriptSelection)
		})
	}
}

// Without the project, its settings are unknown. The close must still work, and
// must not record a session that the project may have turned off. A keyed close
// names the session anyway, because the daemon compares it on a retry.
func TestCloseTranscriptProjectLookupFailure(t *testing.T) {
	const omits = "close: transcript: project unavailable; a new close will omit the transcript\n"
	const identifierOnly = "close: transcript: project unavailable; a new close can record only the session identifier\n"
	for _, tc := range []struct {
		name, override string
		projectFailure bool
		key            []string
		want           *transcript.Transcript
		record         bool
		warning        string
	}{
		{"issue", "", false, nil, nil, false, omits},
		{"project name", "", true, nil, nil, false, omits},
		{"environment says true", "true", false, nil, sessionOne(""), true, identifierOnly},
		{"environment says auto", "auto", false, nil, sessionOne(""), true, identifierOnly},
		{"keyed", "", false, []string{"--idempotency-key", "lookup-retry"}, sessionOne(""), false, omits},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newVersionedFakeDaemon(t, "999.0.0")
			unavailable := func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
			}
			if tc.projectFailure {
				d.Respond("GET "+fakeIssuePath("abc4", ""), fakeShow(fakeIssue("abc4", "moved", func(i *api.IssueOut) { i.ProjectID = otherProjectID })))
				d.Handle("GET /api/v1/projects/"+clitest.Itoa(otherProjectID), unavailable)
			} else {
				d.Handle("GET "+fakeIssuePath("abc4", ""), unavailable)
			}
			d.Respond("POST "+closePath, fakeClosed(t))
			transcriptSettings(t, "[close.transcript]\nenabled=true\n[close.transcript.project.example-project]\nagentsview_url=\"https://team.example\"\n")
			t.Setenv("KATA_CLOSE_TRANSCRIPT_ENABLED", tc.override)
			_, stderr, err := d.Run(append(closeTranscriptArgs, tc.key...)...)
			require.NoError(t, err)
			got := sentClose(t, d)
			assert.Equal(t, tc.want, got.Transcript)
			assert.Equal(t, &api.TranscriptSelection{Record: tc.record}, got.TranscriptSelection)
			assert.Equal(t, tc.warning, stderr)
		})
	}
}

// A retry must still find an issue that was deleted or moved after the first
// close, and must name the session even if its new project records none.
func TestCloseTranscriptKeyedRetryAfterDeleteOrMove(t *testing.T) {
	for _, project := range []int64{fakeProjectID, otherProjectID} {
		d := newTranscriptFakeDaemon(t, project)
		respondOtherProject(d)
		transcriptSettings(t, "[close.transcript]\nenabled=true\n[close.transcript.project.team-project]\nenabled=false\n")
		_, stderr, err := d.Run(append(closeTranscriptArgs, "--idempotency-key", "project-retry")...)
		require.NoError(t, err)
		assert.Empty(t, stderr)
		assert.Equal(t, "true", d.Request(http.MethodGet, fakeIssuePath("abc4", "")).Query.Get("include_deleted"))
		got := sentClose(t, d)
		assert.Equal(t, sessionOne(""), got.Transcript)
		assert.Equal(t, &api.TranscriptSelection{ProjectID: project, Record: project == fakeProjectID}, got.TranscriptSelection)
	}
}
