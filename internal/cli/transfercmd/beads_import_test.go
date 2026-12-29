package transfercmd

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/importlabels"
	"go.kenn.io/kata/internal/shortid"
	"go.kenn.io/kata/internal/testenv"
)

func TestImportBeadsRejectsInputAndTargetFlags(t *testing.T) {
	clitest.SetupKataEnv(t)

	_, err := realdaemon.RunCmdOutput(t, nil, "import", "--source-format", "beads", "--input", "beads.jsonl")
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, ce.Message, "--input")

	_, err = realdaemon.RunCmdOutput(t, nil, "import", "--source-format", "beads", "--target", "target.db")
	ce = clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, ce.Message, "--target")
}

func TestImportRejectsUnsupportedSourceFormat(t *testing.T) {
	clitest.SetupKataEnv(t)

	_, err := realdaemon.RunCmdOutput(t, nil, "import", "--source-format", "bogus")
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, ce.Message, "unsupported import format")
}

func TestImportLegacyFormatBeadsStillSelectsSource(t *testing.T) {
	clitest.SetupKataEnv(t)

	_, err := realdaemon.RunCmdOutput(t, nil, "import", "--format", "beads", "--input", "beads.jsonl")
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, ce.Message, "--input")
}

func TestImportBeadsMissingProjectUnattended(t *testing.T) {
	clitest.ResetFlags(t)
	env := testenv.New(t)
	dir := t.TempDir()

	_, err := realdaemon.RunCLICapture(t, env, dir, "import", "--source-format", "beads", "--json")
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, ce.Message, "run kata init first")
}

func TestImportBeadsAgentMissingProjectDoesNotPrompt(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.StubIsTTY(t, true)
	env := testenv.New(t)
	dir := t.TempDir()

	stdout, stderr, err := realdaemon.RunAtTerminal(t, env, dir, "y\n", "import", "--source-format", "beads", "--agent")

	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, ce.Message, "run kata init first")
	assert.NotContains(t, stdout+stderr, "Run kata init now?")
}

func TestImportBeadsFromLiveBD(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	realdaemon.InstallFakeBD(t)

	out, err := realdaemon.RunCLICapture(t, env, dir, "import", "--source-format", "beads", "--as", "importer")
	require.NoError(t, err)
	assert.Contains(t, out, "imported beads: created 1, updated 0, unchanged 0, comments 1, links 0, skipped external dependencies 2")

	// The importer created exactly one issue; look it up via the DB to get
	// its short_id, then show it.
	rows, err := env.DB.QueryContext(t.Context(),
		"SELECT short_id FROM issues WHERE project_id = ? LIMIT 1", pid)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	require.True(t, rows.Next(), "imported issue not found")
	var short string
	require.NoError(t, rows.Scan(&short))

	show := realdaemon.FetchIssueViaHTTPWithComments(t, env, clitest.ResolvePIDViaHTTP(t, env.URL, dir), short)
	assert.Contains(t, show.Issue.Body, "## Design\n\nUse a queue")
	assert.Contains(t, show.Issue.Body, "beads_external_ref: EXT-42")
	issue, err := env.DB.IssueByID(t.Context(), show.Issue.ID)
	require.NoError(t, err)
	assert.JSONEq(t, `{"deadline_on":"2026-05-10T10:00:00.123Z","scheduled_on":"2026-05-02T10:00:00Z"}`, string(issue.Metadata))
	assert.Contains(t, show.Issue.Body, "Imported from Beads")
	assert.Equal(t, new("alice"), show.Issue.Owner)
	assert.Contains(t, show.Issue.Body, "beads_id: b1")
	assert.Contains(t, show.Issue.Body, "beads_external_dependency: external:other:api")
	assert.Contains(t, show.Issue.Body, "beads_external_dependency: external:other:db")
	require.Len(t, show.Comments, 1)
	assert.Contains(t, show.Comments[0].Body, "Comment body from beads")
}

func TestImportBeadsFromLegacyBD(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	installLegacyFakeBD(t)

	out, err := realdaemon.RunCLICapture(t, env, dir, "import", "--source-format", "beads", "--as", "importer")
	require.NoError(t, err)
	assert.Contains(t, out, "imported beads: created 1, updated 0, unchanged 0, comments 1, links 0")

	rows, err := env.DB.QueryContext(t.Context(),
		"SELECT short_id, owner FROM issues WHERE project_id = ? LIMIT 1", pid)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	require.True(t, rows.Next(), "imported issue not found")
	var short, owner string
	require.NoError(t, rows.Scan(&short, &owner))
	assert.Equal(t, "user-a", owner)

	show := realdaemon.FetchIssueViaHTTPWithComments(t, env, clitest.ResolvePIDViaHTTP(t, env.URL, dir), short)
	require.Len(t, show.Comments, 1)
	assert.Contains(t, show.Comments[0].Body, "Legacy comment")
	assert.Contains(t, show.Issue.Body, "beads_comment_count: 1")

	out, err = realdaemon.RunCLICapture(t, env, dir, "import", "--source-format", "beads", "--as", "importer")
	require.NoError(t, err)
	assert.Contains(t, out, "imported beads: created 0, updated 0, unchanged 1, comments 0, links 0")
}

func TestImportBeadsJSONSummaryFromLiveBD(t *testing.T) {
	env, dir, _ := realdaemon.SetupCLIWorkspace(t)
	realdaemon.InstallFakeBD(t)

	out, err := realdaemon.RunCLICapture(t, env, dir, "import", "--source-format", "beads", "--json", "--as", "importer")
	require.NoError(t, err)

	var summary struct {
		Source                      string   `json:"source"`
		Created                     int      `json:"created"`
		Updated                     int      `json:"updated"`
		Unchanged                   int      `json:"unchanged"`
		Comments                    int      `json:"comments"`
		Links                       int      `json:"links"`
		SkippedExternalDependencies int      `json:"skipped_external_dependencies"`
		Errors                      []string `json:"errors"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &summary), "json output: %s", out)
	assert.True(t, strings.HasSuffix(out, "\n"), "json output must end in a newline: %q", out)
	assert.Equal(t, "beads", summary.Source)
	assert.Equal(t, 1, summary.Created)
	assert.Equal(t, 0, summary.Updated)
	assert.Equal(t, 0, summary.Unchanged)
	assert.Equal(t, 1, summary.Comments)
	assert.Equal(t, 0, summary.Links)
	assert.Equal(t, 2, summary.SkippedExternalDependencies)
	assert.Empty(t, summary.Errors)
}

func TestImportBeadsAgentSummaryFromLiveBD(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	realdaemon.InstallFakeBD(t)

	out, err := realdaemon.RunCLICapture(t, env, dir, "import", "--source-format", "beads", "--agent", "--as", "importer")
	require.NoError(t, err)

	assert.Equal(t, "OK import source_format=beads project="+clitest.Itoa(pid)+" created=1 updated=0 unchanged=0 comments=1 links=0 skipped_external_dependencies=2\n", out)
	assert.NotContains(t, out, "target=")
}

// TestBeadsImport_AssignsShortIDs pins that imported beads issues pick
// up a valid kata short_id from the auto-extend path — the importer
// creates fresh kata ULIDs and the short_id flows through unchanged in
// the per-item JSON output.
func TestBeadsImport_AssignsShortIDs(t *testing.T) {
	env, dir, _ := realdaemon.SetupCLIWorkspace(t)
	realdaemon.InstallFakeBD(t)

	out, err := realdaemon.RunCLICapture(t, env, dir, "import", "--source-format", "beads", "--json", "--as", "importer")
	require.NoError(t, err)

	var result struct {
		Items []struct {
			ExternalID   string `json:"external_id"`
			IssueShortID string `json:"issue_short_id"`
			Status       string `json:"status"`
		} `json:"items"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &result), "json output: %s", out)
	require.NotEmpty(t, result.Items, "import should report per-item results: %s", out)
	for _, item := range result.Items {
		assert.NotEmpty(t, item.ExternalID, "external_id must round-trip")
		assert.True(t, shortid.Valid(item.IssueShortID),
			"short_id %q for external_id %q must be valid", item.IssueShortID, item.ExternalID)
	}
}

func TestImportBeadsPromptNoReturnsInitValidation(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.StubIsTTY(t, true)
	env := testenv.New(t)
	dir := t.TempDir()

	_, stderr, err := realdaemon.RunAtTerminal(t, env, dir, "n\n", "import", "--source-format", "beads")
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, ce.Message, "run kata init first")
	assert.Contains(t, stderr, "No Kata project here. Run kata init now? [y/N]")
}

func installLegacyFakeBD(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake bd is a POSIX shell script; legacy beads import isn't exercised on Windows")
	}
	bin := t.TempDir()
	path := filepath.Join(bin, "bd")
	script := `#!/bin/sh
set -eu
if [ "$*" = "export --readonly --no-memories" ]; then
	echo "Error: unknown flag: --readonly" >&2
	exit 1
elif [ "$*" = "export --no-memories" ]; then
	echo "Error: unknown flag: --no-memories" >&2
	exit 1
elif [ "$#" -eq 1 ] && [ "$1" = "export" ]; then
cat <<'JSONL'
{"id":"legacy-1","title":"Legacy bead","description":"Legacy body","status":"open","priority":1,"issue_type":"task","assignee":" user-a ","created_at":"2025-10-20T10:00:00Z","updated_at":"2025-10-20T10:00:00Z"}
JSONL
elif [ "$#" -eq 3 ] && [ "$1" = "comments" ] && [ "$2" = "legacy-1" ] && [ "$3" = "--json" ]; then
cat <<'JSON'
[{"id":1,"issue_id":"legacy-1","author":"user-b","text":"Legacy comment","created_at":"2025-10-20T11:00:00Z"}]
JSON
else
	echo "unexpected bd args: $*" >&2
	exit 2
fi
`
	require.NoError(t, os.WriteFile(path, []byte(script), 0o755)) //nolint:gosec // test fixture: fake bd script needs executable bit
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestRunBeadsExportDropsOnlyUnsupportedFlags(t *testing.T) {
	tests := []struct {
		name         string
		unsupported  string
		failure      string
		wantCalls    string
		wantReadonly bool
	}{
		{
			name:         "current version",
			wantCalls:    "export --readonly --no-memories\n",
			wantReadonly: true,
		},
		{
			name:         "without no-memories",
			unsupported:  "--no-memories",
			wantCalls:    "export --readonly --no-memories\nexport --readonly\n",
			wantReadonly: true,
		},
		{
			name:        "without readonly",
			unsupported: "--readonly",
			wantCalls:   "export --readonly --no-memories\nexport --no-memories\n",
		},
		{
			name:        "without either flag",
			unsupported: "--readonly --no-memories",
			wantCalls:   "export --readonly --no-memories\nexport --no-memories\nexport\n",
		},
		{
			name:      "read-only refusal is not retried",
			failure:   "operation not supported: readonly",
			wantCalls: "export --readonly --no-memories\n",
		},
		{
			name:        "failure after fallback",
			unsupported: "--readonly --no-memories",
			failure:     "legacy database corrupt",
			wantCalls:   "export --readonly --no-memories\nexport --no-memories\nexport\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bdPath, callsPath := installBDExportFixture(t, tc.unsupported, tc.failure)

			got, readonly, err := runBeadsExport(t.Context(), t.TempDir(), bdPath)

			assert.Equal(t, tc.wantCalls, readFixtureCalls(t, callsPath))
			if tc.failure != "" {
				require.ErrorContains(t, err, tc.failure)
				assert.NotContains(t, err.Error(), "unknown flag")
				return
			}
			require.NoError(t, err)
			assert.Contains(t, string(got), `"id":"legacy-1"`)
			assert.Equal(t, tc.wantReadonly, readonly)
		})
	}
}

// installBDExportFixture installs a bd that rejects the first flag it does not
// support, then fails with failure if it is set.
func installBDExportFixture(t *testing.T, unsupported, failure string) (string, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake bd is a POSIX shell script; beads export fallback isn't exercised on Windows")
	}
	bin := t.TempDir()
	bdPath := filepath.Join(bin, "bd")
	callsPath := filepath.Join(bin, "calls")
	script := `#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$FAKE_BD_CALLS"
for arg in "$@"; do
	case " $FAKE_BD_UNSUPPORTED " in
		*" $arg "*)
			echo "Error: unknown flag: $arg" >&2
			exit 1
			;;
	esac
done
if [ -n "$FAKE_BD_FAILURE" ]; then
	echo "$FAKE_BD_FAILURE" >&2
	exit 1
fi
echo '{"id":"legacy-1"}'
`
	require.NoError(t, os.WriteFile(bdPath, []byte(script), 0o755)) //nolint:gosec // test fixture: fake bd script needs executable bit
	t.Setenv("FAKE_BD_UNSUPPORTED", unsupported)
	t.Setenv("FAKE_BD_FAILURE", failure)
	t.Setenv("FAKE_BD_CALLS", callsPath)
	return bdPath, callsPath
}

func readFixtureCalls(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // test-controlled path
	require.NoError(t, err)
	return string(data)
}

func TestParseBeadsCommentsJSONAcceptsLegacyNumericID(t *testing.T) {
	comments, err := parseBeadsCommentsJSON(strings.NewReader(
		`[{"id":9007199254740993,"issue_id":"legacy-1","author":"user-a","text":"note","created_at":"2026-01-01T00:00:00Z"}]`,
	))

	require.NoError(t, err)
	require.Len(t, comments, 1)
	assert.Equal(t, "9007199254740993", comments[0].ID)
}

func TestParseBeadsCommentsJSONRejectsInvalidIDShape(t *testing.T) {
	_, err := parseBeadsCommentsJSON(strings.NewReader(
		`[{"id":{},"issue_id":"legacy-1","created_at":"2026-01-01T00:00:00Z"}]`,
	))

	require.ErrorContains(t, err, "comment id")
}

func TestParseBeadsCommentsJSONAcceptsKnownShapes(t *testing.T) {
	const list = `[{"id":"c1","issue_id":"b1","author":"user-a","text":"note","created_at":"2026-01-01T00:00:00Z"}]`
	want := []beadsComment{{ID: "c1", IssueID: "b1", Author: "user-a", Text: "note", CreatedAt: mustParseTime(t, "2026-01-01T00:00:00Z")}}
	for _, tc := range []struct {
		name, input string
		want        []beadsComment
	}{
		{"envelope", `{"schema_version":1,"data":` + list + `}`, want},
		{"empty envelope", `{"schema_version":1,"data":[]}`, []beadsComment{}},
		{"null from bd v0.9.11 without comments", `null`, nil},
		{"comments field", `{"comments":` + list + `}`, want},
	} {
		t.Run(tc.name, func(t *testing.T) {
			comments, err := parseBeadsCommentsJSON(strings.NewReader(tc.input))

			require.NoError(t, err)
			assert.Equal(t, tc.want, comments)
		})
	}
}

func TestParseBeadsCommentsJSONRejectsUnknownShapes(t *testing.T) {
	for _, input := range []string{
		`{"schema_version":2,"items":[{"id":"c1"}]}`,
		`{"schema_version":1,"data":{"error":"unavailable"}}`,
		`{"schema_version":1}`,
	} {
		t.Run(input, func(t *testing.T) {
			_, err := parseBeadsCommentsJSON(strings.NewReader(input))

			require.ErrorContains(t, err, "decode beads comments")
		})
	}
}

func TestBuildBeadsImportRequestLegacyFields(t *testing.T) {
	comment := beadsComment{
		ID:        "1",
		IssueID:   "legacy-1",
		Author:    "user-c",
		Text:      "Legacy comment",
		CreatedAt: mustParseTime(t, "2025-10-20T11:00:00Z"),
	}
	tests := []struct {
		name             string
		export           string
		wantOwner        *string
		wantCommentCount int
	}{
		{
			name:             "assignee sets owner and explicit count is preserved",
			export:           `{"id":"legacy-1","title":"Legacy","owner":"creator@example.com","assignee":" alice ","created_at":"2025-10-20T10:00:00Z","updated_at":"2025-10-20T10:00:00Z","comment_count":0}`,
			wantOwner:        new("alice"),
			wantCommentCount: 0,
		},
		{
			name:             "missing assignee leaves issue unowned and omitted count uses comments",
			export:           `{"id":"legacy-1","title":"Legacy","owner":"creator@example.com","created_at":"2025-10-20T10:00:00Z","updated_at":"2025-10-20T10:00:00Z"}`,
			wantOwner:        nil,
			wantCommentCount: 1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req, err := buildBeadsImportRequest(
				strings.NewReader(tc.export),
				map[string][]beadsComment{"legacy-1": {comment}},
				"importer",
			)

			require.NoError(t, err)
			require.Len(t, req.Items, 1)
			assert.Equal(t, tc.wantOwner, req.Items[0].Owner)
			assert.Contains(t, req.Items[0].Body, "beads_comment_count: "+clitest.Itoa(int64(tc.wantCommentCount)))
		})
	}
}

func TestParseBeadsExportAndBuildImportRequest(t *testing.T) {
	export := strings.NewReader(`{"id":"b1","title":"Blocker","description":"blocker body","design":"  ","notes":" ","external_ref":" ","status":"open","priority":1,"issue_type":"task","assignee":"alice","created_at":"2026-05-01T10:00:00Z","created_by":"Alice","updated_at":"2026-05-01T10:00:00Z","labels":["Needs Review","bad label!","` + strings.Repeat("Very Long Label ", 8) + `"],"dependency_count":0,"dependent_count":1,"comment_count":0}
{"id":"b2","title":"Blocked","description":"Body from beads","design":"Use a queue","acceptance_criteria":"Jobs finish","notes":"Keep logs","external_ref":"EXT-42","due_at":"2026-05-10T03:00:00.123-07:00","defer_until":"2026-05-02T10:00:00Z","status":"closed","priority":2,"issue_type":"bug","owner":"bob","created_at":"2026-05-01T11:00:00Z","created_by":"Bob","updated_at":"2026-05-01T12:00:00Z","closed_at":"2026-05-01T12:00:00Z","close_reason":"fixed elsewhere","labels":[],"dependencies":[{"issue_id":"b2","depends_on_id":"b1","type":"blocks","created_at":"2026-05-01T11:30:00Z","created_by":"Bob","metadata":"{}"}],"comment_count":1}
`)
	commentJSON := strings.NewReader(`[{"id":"c1","issue_id":"b2","author":"Bob","text":"comment","created_at":"2026-05-01T11:45:00Z"}]`)
	parsedComments, err := parseBeadsCommentsJSON(commentJSON)
	require.NoError(t, err)
	comments := map[string][]beadsComment{"b2": parsedComments}

	req, err := buildBeadsImportRequest(export, comments, "importer")
	require.NoError(t, err)
	assert.Equal(t, "importer", req.Actor)
	assert.Equal(t, "beads", req.Source)
	require.Len(t, req.Items, 2)

	blocker := req.Items[0]
	raw, err := json.Marshal(blocker)
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(raw, &fields))
	assert.Equal(t, "", fields["scheduled_on"])
	assert.Equal(t, "", fields["deadline_on"])
	assert.Equal(t, "b1", blocker.ExternalID)
	assert.Equal(t, "Blocker", blocker.Title)
	assert.Equal(t, "blocker body", strings.Split(blocker.Body, "\n---\n")[0])
	assert.NotContains(t, blocker.Body, "beads_external_ref:")
	assert.Equal(t, "open", blocker.Status)
	assert.Equal(t, "Alice", blocker.Author)
	require.NotNil(t, blocker.Owner)
	assert.Equal(t, "alice", *blocker.Owner)
	assert.Equal(t, mustParseTime(t, "2026-05-01T10:00:00Z"), blocker.CreatedAt)
	assert.Equal(t, mustParseTime(t, "2026-05-01T10:00:00Z"), blocker.UpdatedAt)
	assert.Nil(t, blocker.ClosedAt)
	assert.Nil(t, blocker.ClosedReason)
	assert.Contains(t, blocker.Labels, "source:beads")
	assert.Contains(t, blocker.Labels, "beads-id:b1")
	assert.Contains(t, blocker.Labels, "needs-review")
	assert.Contains(t, blocker.Labels, "bad-label")
	for _, label := range blocker.Labels {
		assert.LessOrEqual(t, len(label), 64, "label %q should satisfy kata max length", label)
	}
	assert.Contains(t, blocker.Body, "Imported from Beads")
	assert.Contains(t, blocker.Body, "beads_id: b1")
	assert.Contains(t, blocker.Body, "beads_type: task")
	assert.NotContains(t, blocker.Body, "beads_priority:",
		"priority is now a first-class field; footer should not duplicate it")
	require.NotNil(t, blocker.Priority)
	assert.Equal(t, int64(1), *blocker.Priority)
	assert.Contains(t, blocker.Body, `beads_original_labels: ["Needs Review","bad label!"`)
	assert.NotContains(t, blocker.Body, "beads_dependencies")
	assert.NotContains(t, req.Items[1].Body, "beads_dependencies")
	assert.NotContains(t, req.Items[1].Body, "metadata")
	assert.NotContains(t, req.Items[1].Body, "created_by")
	assert.Contains(t, blocker.Body, "beads_created_at: 2026-05-01T10:00:00Z")
	assert.Contains(t, blocker.Body, "beads_updated_at: 2026-05-01T10:00:00Z")
	assert.Contains(t, blocker.Body, "beads_comment_count: 0")
	require.Len(t, blocker.Links, 1)
	assert.Equal(t, "blocks", blocker.Links[0].Type)
	assert.Equal(t, "b2", blocker.Links[0].TargetExternalID, "Beads A depends on B imports as B blocks A")

	blocked := req.Items[1]
	assert.Contains(t, blocked.Body, "Body from beads\n\n## Design\n\nUse a queue\n\n## Acceptance criteria\n\nJobs finish\n\n## Notes\n\nKeep logs\n\n---\nImported from Beads")
	assert.Contains(t, blocked.Body, "beads_external_ref: EXT-42")
	assert.Equal(t, "2026-05-10T10:00:00.123Z", blocked.DeadlineOn)
	assert.Equal(t, "2026-05-02T10:00:00Z", blocked.ScheduledOn)
	assert.NotContains(t, blocked.Body, "beads_due_at:")
	assert.NotContains(t, blocked.Body, "beads_defer_until:")
	assert.Equal(t, "b2", blocked.ExternalID)
	assert.Equal(t, "closed", blocked.Status)
	require.NotNil(t, blocked.ClosedReason)
	assert.Equal(t, "done", *blocked.ClosedReason)
	require.NotNil(t, blocked.ClosedAt)
	assert.Equal(t, mustParseTime(t, "2026-05-01T12:00:00Z"), *blocked.ClosedAt)
	assert.Contains(t, blocked.Body, "beads_close_reason: fixed elsewhere")
	assert.Contains(t, blocked.Labels, "source:beads")
	assert.Contains(t, blocked.Labels, "beads-id:b2")
	require.Len(t, blocked.Comments, 1)
	assert.Equal(t, "c1", blocked.Comments[0].ExternalID)
	assert.Equal(t, "Bob", blocked.Comments[0].Author)
	assert.Equal(t, "comment", blocked.Comments[0].Body)
	assert.Equal(t, mustParseTime(t, "2026-05-01T11:45:00Z"), blocked.Comments[0].CreatedAt)
}

func TestNormalizeKataLabel(t *testing.T) {
	assert.Equal(t, "needs-review", importlabels.Normalize("Needs Review!"))
	assert.Equal(t, "imported", importlabels.Normalize("!!!"))
	assert.Equal(t, "source:beads", importlabels.Normalize("source:beads"))
	long := importlabels.Normalize(strings.Repeat("x", 100))
	assert.LessOrEqual(t, len(long), 64)
	assert.Regexp(t, `^[a-z0-9._:-]+$`, long)
}

func TestMapBeadsPriority(t *testing.T) {
	cases := []struct {
		name string
		in   int
		want *int64
	}{
		{"zero is highest", 0, new(int64(0))},
		{"in range one", 1, new(int64(1))},
		{"top of range", 4, new(int64(4))},
		{"out of range above drops", 5, nil},
		{"negative drops", -1, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mapBeadsPriority(tc.in)
			if tc.want == nil {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, *tc.want, *got)
		})
	}
}

func TestMapBeadsStatus(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"", "open"},
		{"open", "open"},
		{"in_progress", "open"},
		{"blocked", "open"},
		{"ready", "open"},
		{"triage", "open"},
		{"todo", "open"},
		{"closed", "closed"},
		{"done", "closed"},
		{"merged", "closed"},
		{"resolved", "closed"},
		{"some-future-status", "open"}, // unknown defaults to open
	}
	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			assert.Equal(t, tc.want, mapBeadsStatus(tc.raw))
		})
	}
}

func TestBeadsImportsBlockedStatusAsOpenWithLabel(t *testing.T) {
	export := strings.NewReader(`{"id":"b1","title":"Active work","description":"body","status":"blocked","created_at":"2026-05-01T10:00:00Z","created_by":"Alice","updated_at":"2026-05-01T10:00:00Z"}`)
	req, err := buildBeadsImportRequest(export, nil, "importer")
	require.NoError(t, err)
	require.Len(t, req.Items, 1)
	assert.Equal(t, "open", req.Items[0].Status,
		"beads 'blocked' must collapse to kata 'open' so the import doesn't bail")
	assert.Contains(t, req.Items[0].Labels, "beads-status:blocked",
		"original beads status should be preserved as a label")
}

func TestBeadsImportsMergedStatusAsClosed(t *testing.T) {
	export := strings.NewReader(`{"id":"b1","title":"Shipped","description":"body","status":"merged","close_reason":"shipped","closed_at":"2026-05-02T10:00:00Z","created_at":"2026-05-01T10:00:00Z","created_by":"Alice","updated_at":"2026-05-02T10:00:00Z"}`)
	req, err := buildBeadsImportRequest(export, nil, "importer")
	require.NoError(t, err)
	require.Len(t, req.Items, 1)
	assert.Equal(t, "closed", req.Items[0].Status)
	require.NotNil(t, req.Items[0].ClosedReason)
	assert.Equal(t, "done", *req.Items[0].ClosedReason,
		"non-canonical close_reason 'shipped' falls back to kata's 'done'")
}

func TestBeadsRejectsDependencyTargetMissingFromExport(t *testing.T) {
	export := strings.NewReader(`{"id":"b2","title":"Blocked","description":"body","status":"open","created_at":"2026-05-01T10:00:00Z","created_by":"Alice","updated_at":"2026-05-01T10:00:00Z","dependencies":[{"issue_id":"b2","depends_on_id":"missing","type":"blocks"}]}`)
	_, err := buildBeadsImportRequest(export, nil, "importer")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "dependency target")
}

func TestBeadsRejectsOversizedCommentsJSON(t *testing.T) {
	_, err := parseBeadsCommentsJSON(io.LimitReader(repeatedByteReader(' '), maxBeadsCommentsJSONBytes+1))
	require.Error(t, err)
	var ce *cli.Error
	require.True(t, errors.As(err, &ce), "expected validation cliError, got %T", err)
	assert.Equal(t, cli.KindValidation, ce.Kind)
	assert.Equal(t, cli.ExitValidation, ce.ExitCode)
	assert.Contains(t, err.Error(), "beads comments JSON exceeds")
}

type repeatedByteReader byte

func (r repeatedByteReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(r)
	}
	return len(p), nil
}

func mustParseTime(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339Nano, s)
	require.NoError(t, err)
	return ts
}

func TestBeadsDependencyTypes(t *testing.T) {
	export := strings.NewReader(`{"id":"child","title":"Child","dependencies":[{"depends_on_id":"epic","type":"parent-child"},{"depends_on_id":"a","type":"related"},{"depends_on_id":"b","type":"discovered-from"},{"depends_on_id":"epic","type":"unknown"},{"depends_on_id":"a","type":"conditional-blocks"},{"depends_on_id":"b","type":"waits-for"},{"depends_on_id":"epic"}]}
{"id":"epic","title":"Epic"}
{"id":"a","title":"A"}
{"id":"b","title":"B"}`)
	req, err := buildBeadsImportRequest(export, nil, "importer")
	require.NoError(t, err)
	assert.ElementsMatch(t, []beadsImportLinkInput{
		{Type: "parent", TargetExternalID: "epic"},
		{Type: "related", TargetExternalID: "a"},
		{Type: "related", TargetExternalID: "b"},
		{Type: "related", TargetExternalID: "epic"},
	}, req.Items[0].Links)
	for _, item := range req.Items[1:] {
		assert.Equal(t, []beadsImportLinkInput{{Type: "blocks", TargetExternalID: "child"}}, item.Links)
	}
}

func TestImportBeadsAllowsLongRunningRequest(t *testing.T) {
	realdaemon.InstallFakeBD(t)
	t.Setenv("KATA_HTTP_TIMEOUT", "100ms")
	synctest.Test(t, func(t *testing.T) {
		clitest.ResetFlags(t)
		d := clitest.NewFakeDaemon(t)
		d.Handle("POST /api/v1/projects/resolve", func(w http.ResponseWriter, _ *http.Request) {
			clitest.WriteJSON(w, http.StatusOK, map[string]any{
				"project": map[string]any{"id": 7, "uid": "01HZNQ7VFPK1XGD8R5MABCD4BD", "name": "beads-project"},
			})
		})
		d.Handle("POST /api/v1/projects/7/imports", func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(300 * time.Millisecond)
			clitest.WriteJSON(w, http.StatusOK, map[string]any{
				"source": "beads", "created": 1, "updated": 0, "unchanged": 0, "comments": 1, "links": 0,
			})
		})

		out := d.Output("--workspace", d.Dir, "--as", "importer", "import", "--source-format", "beads")
		assert.Contains(t, out, "imported beads: created 1, updated 0, unchanged 0, comments 1, links 0")
	})
}
