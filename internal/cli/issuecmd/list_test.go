package issuecmd

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestList_DefaultsToOpenIssuesInProject(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	other, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	realdaemon.CreateIssue(t, env, pid, "alpha")
	realdaemon.CreateIssue(t, env, pid, "beta")
	realdaemon.CreateIssue(t, env, other.ID, "gamma elsewhere")
	finished := realdaemon.CreateIssue(t, env, pid, "delta finished")
	realdaemon.RunCLI(t, env, dir, "close", finished, "--done", "--message", "completed the work for this closed issue fixture", "--commit", "abc1234")

	out := realdaemon.RunCLI(t, env, dir, "list")
	assert.Contains(t, out, "alpha")
	assert.Contains(t, out, "beta")
	assert.NotContains(t, out, "gamma elsewhere")
	assert.NotContains(t, out, "delta finished")
}

const listPath = fakeProjectPath + "/issues"

// respondList answers a list of one project and of all projects.
func respondList(d *clitest.FakeDaemon, page api.PageMetadata, issues ...api.IssueOut) {
	var scoped api.ListIssuesResponse
	scoped.Body.PageMetadata, scoped.Body.Issues = page, issues
	d.Respond("GET "+listPath, scoped)
	var global api.ListAllIssuesResponse
	global.Body.PageMetadata = page
	for _, issue := range issues {
		global.Body.Issues = append(global.Body.Issues, api.ListGlobalIssueOut{IssueOut: issue, ProjectName: fakeProjectName})
	}
	d.Respond("GET /api/v1/issues", global)
}

var completePage = api.PageMetadata{Complete: true}

func childOf(parent string) func(*api.IssueOut) {
	return func(i *api.IssueOut) {
		i.Parent = &api.LinkPeer{ShortID: parent, Project: fakeProjectName, QualifiedID: fakeProjectName + "#" + parent}
	}
}

// listFixture has every row form: a tree of three levels, a child whose parent
// is not in the results, and a title with terminal control characters.
var listFixture = []api.IssueOut{
	fakeIssue("aaa1", "parent epic", func(i *api.IssueOut) {
		i.Priority, i.Owner, i.Labels = new(int64(1)), new("worker"), []string{"bug", "ui"}
	}),
	fakeIssue("ccc3", "grandchild", childOf("bbb2")),
	fakeIssue("bbb2", "blocked child", childOf("aaa1"), func(i *api.IssueOut) { i.Blocked = true }),
	fakeIssue("ddd4", "last child", childOf("aaa1")),
	fakeIssue("eee5", "orphan child", childOf("zzz9")),
	fakeIssue("fff6", "evil\x1b[2J \"title\"\nwith newline"),
}

func TestList_HumanOutput(t *testing.T) {
	for _, tc := range []struct {
		name, prefix string
		args         []string
	}{
		{"project", "", []string{"list"}},
		{"all", fakeProjectName + "#", []string{"list", "--all"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			respondList(d, completePage, listFixture...)
			ref := func(short string) string { return tc.prefix + short + "        " }
			rows := "○ " + tc.prefix + "aaa1  • P1  [bug] parent epic (worker)\n" +
				"├─ ● " + ref("bbb2") + "blocked child (unowned)\n" +
				"│  └─ ○ " + ref("ccc3") + "grandchild (unowned)\n" +
				"└─ ○ " + ref("ddd4") + "last child (unowned)\n" +
				"○ " + ref("eee5") + "orphan child (unowned)\n" +
				"○ " + ref("fff6") + `evil "title"\nwith newline (unowned)` + "\n"
			footer := "\n" + strings.Repeat("─", 50) + "\nTotal: 6 issues (5 open, 1 blocked)\n\nStatus: ○ open  ● blocked  ✓ closed\n"
			assert.Equal(t, rows+footer, d.Output(tc.args...))
			assert.Equal(t, rows, d.Output(append([]string{"--quiet"}, tc.args...)...))
		})
	}
}

// Agent rows stay flat, in the order of the response, without absent fields.
func TestList_AgentOutput(t *testing.T) {
	for _, tc := range []struct {
		name, prefix string
		args         []string
	}{
		{"project", "", []string{"--agent", "list"}},
		{"all", fakeProjectName + "#", []string{"--agent", "list", "--all"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			respondList(d, completePage, listFixture[0], listFixture[2], fakeIssue("fff6", `quoted "title"`))
			assert.Equal(t, "OK list count=3 complete=true\n"+
				"- issue="+tc.prefix+`aaa1 status=open priority=1 owner=worker labels=bug,ui title="parent epic" revision=1`+"\n"+
				"- issue="+tc.prefix+`bbb2 status=open title="blocked child" revision=1`+"\n"+
				"- issue="+tc.prefix+`fff6 status=open title="quoted \"title\"" revision=1`+"\n",
				d.Output(tc.args...))
		})
	}
}

// Older daemons do not say whether a page is complete, so a full page counts as
// a partial one. The hint goes to stderr, where it stays out of pipelines.
func TestList_ReportsPartialPages(t *testing.T) {
	const hint = "... showing 2 (raise --limit to see more)\n"
	two := listFixture[4:]
	for _, tc := range []struct {
		name            string
		respond         func(d *clitest.FakeDaemon)
		args            []string
		summary, stderr string
	}{
		{"partial", func(d *clitest.FakeDaemon) { respondList(d, api.PageMetadata{}, two...) }, []string{"--limit", "2"}, "Showing: 2 issues (2 open)", hint},
		{"complete page of exactly the limit", func(d *clitest.FakeDaemon) { respondList(d, completePage, two...) }, []string{"--limit", "2"}, "Total: 2 issues (2 open)", ""},
		{"complete", func(d *clitest.FakeDaemon) { respondList(d, completePage, two...) }, []string{"--limit", "10"}, "Total: 2 issues (2 open)", ""},
		{"older daemon, full page", func(d *clitest.FakeDaemon) { d.Respond("GET "+listPath, map[string]any{"issues": two}) }, []string{"--limit", "2"}, "Showing: 2 issues (2 open)", hint},
		{"older daemon, short page", func(d *clitest.FakeDaemon) { d.Respond("GET "+listPath, map[string]any{"issues": two}) }, []string{"--limit", "10"}, "Total: 2 issues (2 open)", ""},
		{"quiet", func(d *clitest.FakeDaemon) { respondList(d, api.PageMetadata{}, two...) }, []string{"--limit", "2", "--quiet"}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			tc.respond(d)
			stdout, stderr, err := d.Run(append([]string{"list"}, tc.args...)...)
			require.NoError(t, err)
			assert.Equal(t, tc.stderr, stderr)
			rows, footer, _ := strings.Cut(stdout, "\n\n")
			assert.Len(t, strings.Split(strings.TrimSpace(rows), "\n"), 2)
			if tc.summary == "" {
				assert.Empty(t, footer)
			} else {
				assert.Contains(t, footer, "\n"+tc.summary+"\n")
			}
		})
	}
	t.Run("json", func(t *testing.T) {
		d := newBoundFakeDaemon(t)
		respondList(d, api.PageMetadata{}, two...)
		stdout, stderr, err := d.Run("--json", "list", "--limit", "2")
		require.NoError(t, err)
		assert.Empty(t, stderr)
		var got struct {
			Issues []map[string]any `json:"issues"`
		}
		require.NoError(t, json.Unmarshal([]byte(stdout), &got))
		assert.Len(t, got.Issues, 2)
	})
}

func TestList_SendsEveryFilter(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want url.Values // besides status=open
	}{
		{nil, url.Values{"limit": {"200"}}},
		{[]string{"--limit", "0"}, url.Values{}},
		{[]string{"--limit", "3", "--unowned"}, url.Values{"limit": {"3"}, "unowned": {"true"}}},
		{[]string{"--limit", "0", "--owner", "worker", "--priority", "0"}, url.Values{"owner": {"worker"}, "priority": {"0"}}},
		{[]string{"--limit", "0", "--label", "HANDOFF", "--label", "beta"}, url.Values{"label": {"HANDOFF", "beta"}}},
		{[]string{"--limit", "0", "--no-label", "alpha", "--no-label", "beta"}, url.Values{"exclude_label": {"alpha", "beta"}}},
		{[]string{"--limit", "0", "--meta", "work.branch=main", "--max-priority", "2"}, url.Values{"meta": {"work.branch=main"}, "max_priority": {"2"}}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			tc.want.Set("status", "open")
			d := newBoundFakeDaemon(t)
			respondList(d, completePage, listFixture...)
			d.Output(append([]string{"list"}, tc.args...)...)
			assert.Equal(t, tc.want, d.Request("GET", listPath).Query)
		})
		// A list of every project has no default limit.
		t.Run("all "+strings.Join(tc.args, " "), func(t *testing.T) {
			if tc.args == nil {
				tc.want.Del("limit")
			}
			d := newBoundFakeDaemon(t)
			respondList(d, completePage, listFixture...)
			d.Output(append([]string{"list", "--all"}, tc.args...)...)
			assert.Equal(t, tc.want, d.Request("GET", "/api/v1/issues").Query)
		})
	}
}

// The fake daemon fails the test if the command looks up a project.
func TestList_AllDoesNotRequireWorkspaceProject(t *testing.T) {
	d := newFakeDaemon(t)
	respondList(d, completePage, listFixture...)
	assert.Contains(t, d.Output("--agent", "list", "--all"), "issue=example-project#aaa1")
}

func TestList_AllAndProjectAreMutuallyExclusive(t *testing.T) {
	_, _, err := clitest.NewFakeDaemon(t).Run("--project", "spoke-project", "list", "--all")
	assert.Equal(t, "--all is mutually exclusive with --project and --workspace", clitest.RequireCLIError(t, err, cli.ExitUsage).Message)
}

func TestList_RejectsNegativeLimit(t *testing.T) {
	_, err := realdaemon.RunCmdOutput(t, nil, "list", "--limit", "-1")
	_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
}

// An empty open list counts the project's closed issues, and agent output
// keeps its header. No footer follows an empty list.
func TestList_EmptyStatusHints(t *testing.T) {
	hint := "Hint: no open issues; 4 closed; see " + printedCommand("kata list --status all", "& 'kata' 'list' '--status' 'all'")
	for _, tc := range []struct {
		name           string
		total          int64
		args           []string
		stdout, stderr string
	}{
		{"human", 4, []string{"list"}, "", hint + "\n"},
		{"agent", 4, []string{"--agent", "list"}, "OK list count=0 complete=true\n", hint + printedCommand(" --agent", " '--agent'") + "\n"},
		{"nothing closed", 0, []string{"list"}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			d.Respond("GET "+listPath, api.ListIssuesResponse{Body: struct {
				api.PageMetadata

				Issues []api.IssueOut `json:"issues"`
			}{PageMetadata: completePage, Issues: []api.IssueOut{}}})
			var count api.ListAllIssuesResponse
			count.Body.PageMetadata, count.Body.Issues = api.PageMetadata{Total: &tc.total}, []api.ListGlobalIssueOut{}
			d.Respond("GET /api/v1/issues", count)

			stdout, stderr, err := d.Run(tc.args...)

			require.NoError(t, err)
			assert.Equal(t, tc.stdout, stdout)
			assert.Equal(t, tc.stderr, stderr)
			assert.Equal(t, url.Values{"project_id": {"7"}, "status": {"closed"}, "limit": {"1"}, "include_total": {"true"}}, d.Request("GET", "/api/v1/issues").Query)
		})
	}
}

// The retry retains the scope, output mode, limit, and membership filters.
// Executing it from an unbound directory finds the counted issue.
// The quoted comma filter excludes one nonexistent label. Splitting it would
// exclude the counted issue's "wont" label. The workspace's apostrophe must
// survive this platform's shell.
func TestList_EmptyStatusHintRetryKeepsFilters(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	hidden := realdaemon.CreateIssue(t, env, pid, "hidden match")
	realdaemon.RunCLI(t, env, dir, "label", "add", hidden, "bug")
	realdaemon.RunCLI(t, env, dir, "label", "add", hidden, "ui")
	realdaemon.RunCLI(t, env, dir, "label", "add", hidden, "wont")
	realdaemon.RunCLI(t, env, dir, "meta", "set", hidden, "work.branch", "needs review")
	for _, title := range []string{"unrelated open", "unrelated closed"} {
		ref := realdaemon.CreateIssue(t, env, pid, title)
		realdaemon.RunCLI(t, env, dir, "label", "add", ref, "bug")
		if title == "unrelated closed" {
			realdaemon.RunCLI(t, env, dir, "close", ref, "--done", "--message", "completed the work for this closed issue fixture", "--commit", "abc1234")
		}
	}
	workspace := filepath.Join(t.TempDir(), "reader's workspace")
	require.NoError(t, os.Mkdir(workspace, 0o700))
	t.Chdir(t.TempDir())
	ctx := clitest.ContextWithBaseURL(t.Context(), env.URL)

	out, stderr, err := clitest.ExecuteRootCapture(t, ctx, "list", "--project", "kata", "--workspace", workspace, "--json", "--quiet", "--as", "example-agent",
		"--status", "closed", "--label", "bug", "--label", "ui", "--no-label", `"wont,fix"`, "--meta", "work.branch=needs review", "--limit", "1")
	require.NoError(t, err, stderr)
	assert.Empty(t, stderr)
	var got struct {
		Hints []cli.Hint `json:"hints"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Len(t, got.Hints, 1)
	next := "kata list --status all --project kata --workspace '" + strings.ReplaceAll(workspace, "'", `'\''`) + "' --json --quiet --limit 1 --label bug --label ui --no-label '\"wont,fix\"' --meta 'work.branch=needs review'"
	if runtime.GOOS == "windows" {
		next = "& 'kata' 'list' '--status' 'all' '--project' 'kata' '--workspace' '" + strings.ReplaceAll(workspace, "'", "''") + "' '--json' '--quiet' '--limit' '1' '--label' 'bug' '--label' 'ui' '--no-label' '\"wont,fix\"' '--meta' 'work.branch=needs review'"
	}
	assert.Equal(t, cli.Hint{Code: "excluded_open", Message: "no closed issues match the filters; 1 open match; see " + next, Next: next}, got.Hints[0])

	out, stderr, err = clitest.ExecuteRootCapture(t, ctx, retryShellArgs(t, got.Hints[0].Next)...)
	require.NoError(t, err, stderr)
	assert.Contains(t, out, "hidden match")
	assert.NotContains(t, out, "unrelated")
}

func retryShellArgs(t *testing.T, command string) []string {
	t.Helper()
	// The shell prints the arguments it would pass to kata, one per line.
	shell := []string{"sh", "-c", `kata() { printf '%s\n' "$@"; }; ` + command}
	if runtime.GOOS == "windows" {
		shell = []string{"pwsh", "-NoProfile", "-Command", "function kata { $args }; " + command}
	}
	output, err := exec.CommandContext(t.Context(), shell[0], shell[1:]...).Output() //nolint:gosec // G204: the test runs the emitted retry.
	require.NoError(t, err)
	return strings.Split(strings.TrimSpace(strings.ReplaceAll(string(output), "\r\n", "\n")), "\n")
}

// The count runs once, scoped to the listed project, only for an empty first
// page with one status whose output can show it. A failed count keeps the
// empty list, and --quiet suppresses only text.
func TestList_EmptyStatusHintRequests(t *testing.T) {
	scoped := []string{"--json", "list", "--project", "spoke-project"}
	for _, tt := range []struct {
		name  string
		args  []string
		calls int32
		next  []string // flags after "kata list --status all" in the hint
	}{
		{"scoped", scoped, 2, []string{"--project", "spoke-project", "--json"}},
		{"global", []string{"--json", "list", "--all"}, 2, []string{"--json", "--all"}},
		{"quiet-json", append(scoped, "--quiet"), 2, []string{"--project", "spoke-project", "--json", "--quiet"}},
		{"nonempty", scoped, 1, nil},
		{"all-status", append(scoped, "--status", "all"), 1, nil},
		{"cursor", append(scoped, "--sort", "created", "--cursor", "next-page"), 1, nil},
		{"count-failed", scoped, 2, nil},
		{"missing-total", scoped, 2, nil},
		{"quiet-text", []string{"--quiet", "list", "--project", "spoke-project"}, 1, nil},
		{"quiet-agent", []string{"--quiet", "--agent", "list", "--project", "spoke-project"}, 1, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			server := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/health":
					_, _ = fmt.Fprint(w, `{"ok":true,"api_schema_version":"0.27.0"}`)
				case "/api/v1/projects/resolve":
					_, _ = fmt.Fprint(w, `{"project":{"id":1,"name":"spoke-project"}}`)
				case "/api/v1/projects/1/issues", "/api/v1/issues":
					calls.Add(1)
					query := r.URL.Query()
					if query.Get("status") != "closed" {
						if tt.name == "nonempty" {
							_, _ = fmt.Fprint(w, `{"issues":[{"id":1,"project_id":1,"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAV","short_id":"abcd","qualified_id":"spoke-project#abcd","title":"a match","body":"matching issue body","status":"open","author":"tester","created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z","revision":1,"metadata":{}}],"complete":true,"truncated":false}`)
						} else {
							_, _ = fmt.Fprint(w, `{"issues":[],"complete":true}`)
						}
						return
					}
					assert.Equal(t, "/api/v1/issues", r.URL.Path)
					wantProject := "1"
					if tt.name == "global" {
						wantProject = ""
					}
					assert.Equal(t, wantProject, query.Get("project_id"))
					assert.Equal(t, "1", query.Get("limit"))
					switch tt.name {
					case "count-failed":
						w.WriteHeader(http.StatusServiceUnavailable)
						_, _ = fmt.Fprint(w, `{"error":{"code":"unavailable","message":"count unavailable"}}`)
					case "missing-total":
						_, _ = fmt.Fprint(w, `{"issues":[],"complete":true}`)
					default:
						_, _ = fmt.Fprint(w, `{"issues":[],"complete":true,"total":4}`)
					}
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			out, stderr, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), server.URL), tt.args...)
			require.NoError(t, err)
			assert.Empty(t, stderr)
			assert.Equal(t, tt.calls, calls.Load())
			if tt.args[0] != "--json" {
				return
			}
			var got map[string]any
			require.NoError(t, json.Unmarshal([]byte(out), &got))
			if tt.name == "nonempty" {
				require.Len(t, got["issues"], 1)
				assert.Equal(t, "abcd", got["issues"].([]any)[0].(map[string]any)["short_id"])
			}
			if tt.next == nil {
				assert.NotContains(t, got, "hints")
				return
			}
			next := "kata list --status all " + strings.Join(tt.next, " ")
			if runtime.GOOS == "windows" {
				next = "& 'kata' 'list' '--status' 'all' '" + strings.Join(tt.next, "' '") + "'"
			}
			assert.Equal(t, []any{map[string]any{"code": "excluded_closed", "message": "no open issues; 4 closed; see " + next, "next": next}}, got["hints"])
		})
	}
}
