package issuecmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

const searchPath = fakeProjectPath + "/search"

// searchResponse is a complete lexical page with one hit for each issue.
func searchResponse(query string, issues ...api.IssueOut) api.SearchResponse {
	var out api.SearchResponse
	out.Body.Query, out.Body.Mode, out.Body.Complete, out.Body.Results = query, "lexical", true, []api.SearchHit{}
	for _, issue := range issues {
		out.Body.Results = append(out.Body.Results, api.SearchHit{Issue: issue.Issue, Score: 1, MatchedIn: []string{"title"}})
	}
	return out
}

// The printed command must find the next page from any folder. The workspace's
// apostrophe must survive the shell, and the comma must stay in its label.
func TestSearch_ContinuationCommandKeepsQueryAndFilters(t *testing.T) {
	d := newBoundFakeDaemon(t)
	page := searchResponse("inventory --export", fakeIssue("aaa1", "inventory export"))
	page.Body.Complete, page.Body.NextCursor = false, "page-2"
	d.Respond("GET "+searchPath, page)
	workspace := filepath.Join(t.TempDir(), "reader's workspace")
	require.NoError(t, os.Mkdir(workspace, 0o700))

	_, stderr, err := d.Run("search", "--project", fakeProjectName, "--workspace", workspace, "--lexical", "--status", "open", "--limit", "1", "--include-deleted",
		"--label", "bug", "--label", "ui", "--no-label", `"wont,fix"`, "--no-label", ",excluded", "--", "inventory", "--export")

	require.NoError(t, err)
	assert.Equal(t, "search results are incomplete; continue with "+printedCommand(
		"kata search --lexical --cursor page-2 --project example-project --workspace '"+strings.ReplaceAll(workspace, "'", `'\''`)+
			`' --status open --limit 1 --include-deleted --label bug --label ui --no-label '"wont,fix"' --no-label '""' --no-label excluded -- inventory --export`,
		"& 'kata' 'search' '--lexical' '--cursor' 'page-2' '--project' 'example-project' '--workspace' '"+strings.ReplaceAll(workspace, "'", "''")+
			`' '--status' 'open' '--limit' '1' '--include-deleted' '--label' 'bug' '--label' 'ui' '--no-label' '"wont,fix"' '--no-label' '""' '--no-label' 'excluded' '--' 'inventory' '--export'`,
	)+"\n", stderr)

	d.Output("search", "--cursor", "page-2", "--project", fakeProjectName, "--workspace", workspace, "--limit", "1", "--include-deleted", "--lexical", "--status", "open",
		"--label", "bug", "--label", "ui", "--no-label", `"wont,fix"`, "--no-label", `""`, "--no-label", "excluded", "--", "inventory", "--export")
	requests := d.Requests("GET", searchPath)
	require.Len(t, requests, 2)
	want := url.Values{
		"q": {"inventory --export"}, "limit": {"1"}, "mode": {"lexical"}, "sort": {"oldest"}, "status": {"open"}, "include_deleted": {"true"},
		"label": {"bug", "ui"}, "exclude_label": {"", "excluded", "wont,fix"},
	}
	assert.Equal(t, want, requests[0].Query)
	want.Set("cursor", "page-2")
	assert.Equal(t, want, requests[1].Query)
}

func TestSearch_ContinuationRendering(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    cli.OutputMode
		quiet   bool
		body    string
		wantErr string
		wantOut string
	}{
		{"complete", cli.OutputHuman, false, `{"complete":true,"results":[]}`, "", ""},
		{"no cursor", cli.OutputHuman, false, `{"complete":false,"results":[]}`, "search results are incomplete\n", ""},
		{"quiet", cli.OutputHuman, true, `{"complete":false,"next_cursor":"next","results":[]}`, "", ""},
		{"json", cli.OutputJSON, false, `{"complete":false,"next_cursor":"next","results":[]}`, "", ""},
		{"agent", cli.OutputAgent, false, `{"complete":false,"next_cursor":"next","results":[]}`, "", "next_cursor=next"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.ResetFlags(t)
			cli.Flags.Mode, cli.Flags.Quiet = tc.mode, tc.quiet
			cmd := NewSearchCmd()
			var out, stderr bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&stderr)
			require.NoError(t, printSearchResults(cmd, []byte(tc.body), ""))
			assert.Equal(t, tc.wantErr, stderr.String())
			if tc.quiet {
				assert.Empty(t, out.String())
			} else if tc.wantOut != "" {
				assert.Contains(t, out.String(), tc.wantOut)
			}
		})
	}
}

// renderSearch drives printSearchResults directly: it sets the active output
// mode, feeds the raw response body, and returns captured stdout. It isolates
// the rendering contract (header rule, score precision, agent field order) from
// daemon round-trips, mirroring the cobra output-capture pattern used by the
// other cmd/kata tests.
func renderSearch(t *testing.T, mode cli.OutputMode, body string) string {
	t.Helper()
	return renderSearchIn(t, mode, body, "")
}

// renderSearchIn is renderSearch for a search run inside the named project,
// which decides whether a closed row's successor prints bare or qualified.
func renderSearchIn(t *testing.T, mode cli.OutputMode, body, project string) string {
	t.Helper()
	clitest.ResetFlags(t)
	cli.Flags.Mode = mode
	cmd := &cobra.Command{}
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	require.NoError(t, printSearchResults(cmd, []byte(body), project))
	return buf.String()
}

func TestSearchShowsWebURLs(t *testing.T) {
	body := `{"query":"test","mode":"semantic","results":[{"issue":{"id":0,"short_id":"abc1","title":"remote","status":"open"},"web_url":"https://hub.example/kata?issue=abc1","score":0.9,"matched_in":["semantic"]},{"issue":{"id":2,"short_id":"abc2","title":"local","status":"open"},"web_url":"https://spoke.example/kata?issue=abc2","score":0.8,"matched_in":["semantic"]}]}`
	for _, mode := range []cli.OutputMode{cli.OutputHuman, cli.OutputAgent} {
		out := renderSearch(t, mode, body)
		require.Contains(t, out, "https://hub.example/kata?issue=abc1")
		require.Contains(t, out, "https://spoke.example/kata?issue=abc2")
	}
}

func TestSearch_ReturnsMatchedIssues(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	realdaemon.CreateIssue(t, env, pid, "fix login crash on Safari")
	realdaemon.CreateIssue(t, env, pid, "unrelated issue")

	out := realdaemon.RunCLI(t, env, dir, "search", "login Safari")
	assert.Contains(t, out, "fix login crash on Safari")
	assert.NotContains(t, out, "unrelated issue")
}

// Lexical search returns only issues that contain every word. An agent that
// adds context words to its query gets nothing back and files a duplicate, so
// an empty multi-word search says why.
func TestSearch_EmptyOutput(t *testing.T) {
	const hint = "no issue contains every word; search again with fewer words"
	for _, tc := range []struct {
		name           string
		args           []string
		stdout, stderr string
	}{
		{"one word", []string{"--agent", "search", "login"}, "OK search count=0 query=login mode=lexical complete=true\n", ""},
		{"agent", []string{"--agent", "search", "paginate inventory"}, "OK search count=0 query=\"paginate inventory\" mode=lexical complete=true\n", "Hint: " + hint + "\n"},
		{"human", []string{"search", "paginate", "inventory"}, "no matches\n", "Hint: " + hint + "\n"},
		{"quiet", []string{"--quiet", "search", "paginate inventory"}, "", ""},
		{"later page", []string{"--agent", "search", "--lexical", "--cursor", "next", "paginate inventory"}, "OK search count=0 query=\"paginate inventory\" mode=lexical complete=true\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			d.Handle("GET "+searchPath, func(w http.ResponseWriter, r *http.Request) {
				clitest.WriteJSON(w, http.StatusOK, searchResponse(r.URL.Query().Get("q")).Body)
			})
			stdout, stderr, err := d.Run(tc.args...)
			require.NoError(t, err)
			assert.Equal(t, tc.stdout, stdout)
			assert.Equal(t, tc.stderr, stderr)
		})
	}
	for name, tc := range map[string]struct {
		args []string
		want any
	}{
		"json":            {[]string{"--json", "search", "paginate inventory"}, []any{map[string]any{"code": "every_word_required", "message": hint}}},
		"json later page": {[]string{"--json", "search", "--lexical", "--cursor", "next", "paginate inventory"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			d.Respond("GET "+searchPath, searchResponse("paginate inventory"))
			stdout, stderr, err := d.Run(tc.args...)
			require.NoError(t, err)
			assert.Empty(t, stderr)
			var got map[string]any
			require.NoError(t, json.Unmarshal([]byte(stdout), &got))
			assert.Equal(t, []any{}, got["results"])
			assert.Equal(t, tc.want, got["hints"])
		})
	}
}

func TestSearch_ResultsNeedNoHint(t *testing.T) {
	d := newBoundFakeDaemon(t)
	d.Respond("GET "+searchPath, searchResponse("paginate partial", fakeIssue("aaa1", "paginate drops the last partial page")))
	stdout, stderr, err := d.Run("--agent", "search", "paginate partial")
	require.NoError(t, err)
	assert.Contains(t, stdout, "count=1")
	assert.Empty(t, stderr)
}

func TestSearch_EmptyQueryIsValidationError(t *testing.T) {
	_, _, err := clitest.NewFakeDaemon(t).Run("search", "  ")
	assert.Equal(t, "query must be non-empty", clitest.RequireCLIError(t, err, cli.ExitValidation).Message)
}

// TestSearchHumanBaselineLexicalUnchanged pins that plain lexical output (the
// unconfigured daemon, auto-with-embeddings-off, and explicit --lexical) stays
// byte-identical to today: no mode header, %.2f scores.
func TestSearchHumanBaselineLexicalUnchanged(t *testing.T) {
	body := `{"query":"login","mode":"lexical","results":[
	  {"issue":{"short_id":"abc4","title":"Fix login","status":"open"},"score":1.23,"matched_in":["title"]}]}`
	out := renderSearch(t, cli.OutputHuman, body)
	if strings.Contains(out, "# mode=") {
		t.Fatalf("baseline lexical must not print a mode header:\n%s", out)
	}
	if !strings.Contains(out, "abc4") || !strings.Contains(out, "1.23") {
		t.Fatalf("row format changed:\n%s", out)
	}
}

// TestSearchHumanDegradedAutoPrintsNote pins that a degraded lexical result
// (auto fell back because the embedder is down) still prints a labeled note so
// the human knows semantic results are missing.
func TestSearchHumanDegradedAutoPrintsNote(t *testing.T) {
	body := `{"query":"login","mode":"lexical","degraded":true,"degraded_reason":"embedder unreachable","results":[]}`
	out := renderSearch(t, cli.OutputHuman, body)
	if !strings.Contains(out, "# mode=lexical") || !strings.Contains(out, "degraded") {
		t.Fatalf("degraded auto must print a note:\n%s", out)
	}
}

// TestSearchHumanHybridUsesHigherPrecision pins the %.4f precision for hybrid
// (and semantic) scores, which cluster around 0.01-0.03 and would flatten
// under %.2f, plus the mode header.
func TestSearchHumanHybridUsesHigherPrecision(t *testing.T) {
	body := `{"query":"login","mode":"hybrid","results":[
	  {"issue":{"short_id":"abc4","title":"Fix login","status":"open"},"score":0.0163,"matched_in":["title","semantic"]}]}`
	out := renderSearch(t, cli.OutputHuman, body)
	if !strings.Contains(out, "# mode=hybrid") {
		t.Fatalf("hybrid must print mode header:\n%s", out)
	}
	if !strings.Contains(out, "0.0163") {
		t.Fatalf("hybrid must use %%.4f precision:\n%s", out)
	}
}

// TestSearchAgentAppendsMode pins the appended agent field order: mode= follows
// count= and query= without disturbing their names or positions.
func TestSearchAgentAppendsMode(t *testing.T) {
	body := `{"query":"login","mode":"lexical","results":[
	  {"issue":{"short_id":"abc4","title":"Fix login","status":"open"},"score":1.2,"matched_in":["title"]}]}`
	out := renderSearch(t, cli.OutputAgent, body)
	if !strings.Contains(out, "OK search count=1 query=login mode=lexical") {
		t.Fatalf("agent header order wrong:\n%s", out)
	}
}

func TestSearchAgentIncludesBoundedTaskContext(t *testing.T) {
	body := `{"query":"needle","mode":"lexical","results":[
	  {"issue":{"short_id":"abc4","title":"Investigate the worker","body":"zero one two three four five six seven eight nine ten eleven twelve thirteen fourteen needle nearby context sixteen seventeen eighteen nineteen twenty twenty-one twenty-two twenty-three twenty-four twenty-five twenty-six twenty-seven twenty-eight twenty-nine thirty thirty-one thirty-two thirty-three distant-tail","status":"open","owner":"alice","priority":2,"revision":7},"score":1.2,"matched_in":["body"]}]}`
	out := renderSearch(t, cli.OutputAgent, body)

	assert.Contains(t, out, "issue=abc4")
	assert.Contains(t, out, `title="Investigate the worker"`)
	assert.Contains(t, out, "status=open")
	assert.Contains(t, out, "owner=alice")
	assert.Contains(t, out, "priority=2")
	assert.Contains(t, out, "revision=7")
	assert.Contains(t, out, "needle nearby context")
	assert.NotContains(t, out, "distant-tail")
	assert.NotContains(t, out, "body=")
}

func TestSearchAgentExcerptKeepsMatchAfterLongContext(t *testing.T) {
	prefix := strings.Repeat("supercalifragilisticexpialidociousword ", 8)
	excerpt := searchAgentExcerpt("needle", prefix+"needle useful context after the match")

	assert.Contains(t, excerpt, "needle")
	assert.LessOrEqual(t, len([]rune(excerpt)), agentSearchExcerptLimit)
}

func TestSearchAgentExcerptSplitsQueryPunctuationLikeSearch(t *testing.T) {
	prefix := strings.Repeat("prefix ", 30)
	excerpt := searchAgentExcerpt("foo-bar", prefix+"foo bar useful context")

	assert.Contains(t, excerpt, "foo bar useful context")
}

func TestSearchAgentExcerptDoesNotMatchInsideAnotherToken(t *testing.T) {
	body := "catalog " + strings.Repeat("filler ", 30) + "log useful context"
	excerpt := searchAgentExcerpt("log", body)

	assert.Contains(t, excerpt, "log useful context")
}

func TestSearchAgentExcerptFoldsDiacriticsLikeSearch(t *testing.T) {
	prefix := strings.Repeat("prefix ", 30)

	assert.Contains(t, searchAgentExcerpt("cafe", prefix+"café useful context"), "café useful context")
	assert.Contains(t, searchAgentExcerpt("café", prefix+"cafe useful context"), "cafe useful context")
}

// TestSearch_ModeFlagsMutuallyExclusive pins that --lexical/--hybrid/--semantic
// cannot be combined; each conflicting pair is a validation error.
func TestSearch_ModeFlagsMutuallyExclusive(t *testing.T) {
	pairs := [][]string{
		{"--lexical", "--hybrid"},
		{"--lexical", "--semantic"},
		{"--hybrid", "--semantic"},
	}
	for _, p := range pairs {
		args := append([]string{"search", "x"}, p...)
		_, err := realdaemon.RunCmdOutput(t, nil, args...)
		_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
	}
}

// TestSearchHumanDegradedLexicalKeepsTwoDecimals pins that degraded-lexical
// results (BM25 scores) keep %.2f — only hybrid/semantic use %.4f.
func TestSearchHumanDegradedLexicalKeepsTwoDecimals(t *testing.T) {
	body := `{"query":"login","mode":"lexical","degraded":true,"degraded_reason":"embedder unreachable","results":[
	  {"issue":{"short_id":"abc4","title":"Fix login","status":"open"},"score":2.5,"matched_in":["title"]}]}`
	out := renderSearch(t, cli.OutputHuman, body)
	if !strings.Contains(out, "2.50") || strings.Contains(out, "2.5000") {
		t.Fatalf("degraded-lexical must use %%.2f, not %%.4f:\n%s", out)
	}
}

// TestSearchHumanOldDaemonEmptyModeRendersAsLexical pins that a response with
// no "mode" field (a pre-0.3.0 daemon, reachable only in remote-client mode)
// renders as the lexical baseline rather than a bare "# mode=" line.
func TestSearchHumanOldDaemonEmptyModeRendersAsLexical(t *testing.T) {
	body := `{"query":"login","results":[
	  {"issue":{"short_id":"abc4","title":"Fix login","status":"open"},"score":1.23,"matched_in":["title"]}]}`
	out := renderSearch(t, cli.OutputHuman, body)
	if strings.Contains(out, "# mode=") {
		t.Fatalf("empty mode must not print a header:\n%s", out)
	}
	if !strings.Contains(out, "1.23") {
		t.Fatalf("empty mode must render lexical %%.2f rows:\n%s", out)
	}
}

func TestSearch_SendsEveryFilter(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want url.Values
	}{
		{[]string{"sprocket"}, url.Values{"q": {"sprocket"}, "limit": {"20"}}},
		{[]string{"sprocket", "teeth", "--limit", "3"}, url.Values{"q": {"sprocket teeth"}, "limit": {"3"}}},
		{[]string{"sprocket", "--label", "alpha", "--label", "beta"}, url.Values{"q": {"sprocket"}, "limit": {"20"}, "label": {"alpha", "beta"}}},
		{[]string{"sprocket", "--no-label", "alpha", "--no-label", "beta"}, url.Values{"q": {"sprocket"}, "limit": {"20"}, "exclude_label": {"alpha", "beta"}}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			d.Respond("GET "+searchPath, searchResponse("sprocket", fakeIssue("aaa1", "sprocket teeth")))
			d.Output(append([]string{"search"}, tc.args...)...)
			assert.Equal(t, tc.want, d.Request("GET", searchPath).Query)
		})
	}
}

// TestSearch_RejectsNonPositiveLimit covers hammer-test #5: --limit
// 0/-1 used to be silently treated as "no limit" because
// the request only set the param when limit > 0. Now mirrors
// list/ready/events/daemon-logs validation.
func TestSearch_RejectsNonPositiveLimit(t *testing.T) {
	for _, lim := range []string{"0", "-1"} {
		_, err := realdaemon.RunCmdOutput(t, nil, "search", "x", "--limit", lim)
		_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
	}
}

func TestSearchCredentialFallbackIsSilentButLabeled(t *testing.T) {
	for _, mode := range []cli.OutputMode{cli.OutputHuman, cli.OutputAgent, cli.OutputJSON} {
		t.Run(string(mode), func(t *testing.T) {
			clitest.ResetFlags(t)
			cli.Flags.Mode = mode
			cmd := &cobra.Command{}
			var out, stderr bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&stderr)
			body := `{"query":"credential","mode":"lexical","degraded":true,"degraded_reason":"semantic search unavailable: no embedding API key (env EXAMPLE_KEY is unset)","results":[]}`
			require.NoError(t, printSearchResults(cmd, []byte(body), ""))
			assert.Empty(t, stderr.String())
			assert.Contains(t, out.String(), "EXAMPLE_KEY")
			if mode == cli.OutputHuman {
				assert.Contains(t, out.String(), "# mode=lexical degraded:")
			} else {
				assert.Contains(t, out.String(), "degraded")
			}
		})
	}
}

func TestSearchPlainLexicalHasNoFallbackWarning(t *testing.T) {
	clitest.ResetFlags(t)
	cli.Flags.Mode = cli.OutputHuman
	cmd := &cobra.Command{}
	var out, stderr bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&stderr)
	require.NoError(t, printSearchResults(cmd, []byte(`{"query":"credential","mode":"lexical","results":[]}`), ""))
	assert.Empty(t, stderr.String())
}

func TestSearchSuggestsSettings(t *testing.T) {
	const hint = "Search by meaning is off; turn it on in Settings (kata ui) or run kata daemon local-embeddings.\n"
	for _, tc := range []struct {
		name       string
		flags      []string
		configured string // the header; "" for an older daemon that does not send it
		remote     bool
		want       string
	}{
		{name: "human", configured: "false", want: hint},
		{name: "quiet", flags: []string{"--quiet"}, configured: "false"},
		{name: "agent", flags: []string{"--agent"}, configured: "false"},
		{name: "explicit", flags: []string{"--lexical"}, configured: "false", want: hint},
		{name: "json", flags: []string{"--json"}, configured: "false", want: hint},
		{name: "configured", flags: []string{"--lexical", "--json"}, configured: "true"},
		{name: "remote", flags: []string{"--json"}, configured: "false", remote: true},
		{name: "missing header"},
		{name: "continuation", flags: []string{"--lexical", "--cursor", "next"}, configured: "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			d.Handle("GET "+searchPath, func(w http.ResponseWriter, _ *http.Request) {
				if tc.configured != "" {
					w.Header().Set("X-Kata-Embeddings-Configured", tc.configured)
				}
				clitest.WriteJSON(w, http.StatusOK, searchResponse("login", fakeIssue("aaa1", "login crash")).Body)
			})
			ctx := d.Context()
			if tc.remote {
				// The settings of a remote daemon belong to someone else.
				t.Setenv("KATA_SERVER", d.URL)
				ctx = t.Context()
				d.Respond("GET /api/v1/ping", map[string]any{"ok": true, "service": "kata"})
			}
			stdout, stderr, err := clitest.ExecuteRootCapture(t, ctx, append([]string{"search", "login"}, tc.flags...)...)
			require.NoError(t, err)
			assert.Contains(t, stdout, "login crash")
			assert.Equal(t, tc.want, stderr)
		})
	}
}

// writeSearchConfig sets the kata configuration of this test.
func writeSearchConfig(t *testing.T, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(clitest.SetupKataEnv(t), "config.toml"), []byte(content), 0o600))
}

func TestSearchDefaultStatus(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		args         []string
		want         []string // the status sent
		wantErr      string
	}{
		{name: "no config"},
		{name: "default open", config: "[search]\ndefault_status = 'open'", want: []string{"open"}},
		{name: "default closed", config: "[search]\ndefault_status = 'closed'", want: []string{"closed"}},
		{name: "default all", config: "[search]\ndefault_status = 'all'"},
		{name: "flag all overrides", config: "[search]\ndefault_status = 'open'", args: []string{"--status", "all"}},
		{name: "flag closed overrides", config: "[search]\ndefault_status = 'open'", args: []string{"--status", "closed"}, want: []string{"closed"}},
		{name: "invalid default", config: "[search]\ndefault_status = 'bogus'", wantErr: "search.default_status must be open, closed or all"},
		{name: "explicit status skips invalid default", config: "[search]\ndefault_status = 'bogus'", args: []string{"--status", "open"}, want: []string{"open"}},
		{name: "invalid flag", args: []string{"--status", "bogus"}, wantErr: "--status must be open, closed or all"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeSearchConfig(t, tc.config)
			d := newBoundFakeDaemon(t)
			d.Respond("GET "+searchPath, searchResponse("needle", fakeIssue("aaa1", "needle")))
			_, _, err := d.Run(append([]string{"search", "needle"}, tc.args...)...)
			if tc.wantErr != "" {
				assert.Contains(t, clitest.RequireCLIError(t, err, cli.ExitValidation).Message, tc.wantErr)
				assert.Empty(t, d.Requests("GET", searchPath))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, d.Request("GET", searchPath).Query["status"])
		})
	}
}

func TestSearch_ContinuationKeepsEffectiveStatus(t *testing.T) {
	const config = "[search]\ndefault_status = 'open'"
	for _, tc := range []struct {
		name, config string
		args         []string
		posix, ps    string // the status in the printed command
	}{
		{name: "config default", config: config, posix: " --status open", ps: " '--status' 'open'"},
		{name: "explicit all over config", config: config, args: []string{"--status", "all"}, posix: " --status all", ps: " '--status' 'all'"},
		{name: "no status"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeSearchConfig(t, tc.config)
			d := newBoundFakeDaemon(t)
			page := searchResponse("paging", fakeIssue("aaa1", "paging first"))
			page.Body.Complete, page.Body.NextCursor = false, "page-2"
			d.Respond("GET "+searchPath, page)
			_, stderr, err := d.Run(append([]string{"search", "paging", "--lexical", "--limit", "1"}, tc.args...)...)
			require.NoError(t, err)
			assert.Equal(t, "search results are incomplete; continue with "+printedCommand(
				"kata search --lexical --cursor page-2"+tc.posix+" --limit 1 -- paging",
				"& 'kata' 'search' '--lexical' '--cursor' 'page-2'"+tc.ps+" '--limit' '1' '--' 'paging'")+"\n", stderr)
		})
	}
}

// An empty first page narrowed by [search].default_status names the hidden
// status and a command that shows it. The JSON form is in
// TestSearch_DefaultStatusHintRequests.
func TestSearch_DefaultStatusHint(t *testing.T) {
	writeSearchConfig(t, "[search]\ndefault_status = 'open'\n")
	d := newBoundFakeDaemon(t)
	d.Handle("GET "+searchPath, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("status") == "open" {
			clitest.WriteJSON(w, http.StatusOK, searchResponse("needle").Body)
			return
		}
		hidden := fakeIssue("aaa1", "needle hidden match", func(i *api.IssueOut) { i.Status = "closed" })
		clitest.WriteJSON(w, http.StatusOK, searchResponse("needle", hidden).Body)
	})
	const message = "Hint: no open issues match; [search].default_status hides closed matches; see "
	for _, tc := range []struct {
		args    []string
		command string
	}{
		{[]string{"search", "needle"}, printedCommand("kata search --status all -- needle", "& 'kata' 'search' '--status' 'all' '--' 'needle'")},
		{[]string{"--agent", "search", "needle"}, printedCommand("kata search --status all --agent -- needle", "& 'kata' 'search' '--status' 'all' '--agent' '--' 'needle'")},
	} {
		_, stderr, err := d.Run(tc.args...)
		require.NoError(t, err)
		assert.Equal(t, message+tc.command+"\n", stderr)
	}
	assert.Contains(t, d.Output("search", "--status", "all", "--", "needle"), "needle hidden match")
}

// The probe for the hidden status runs once, lexical unless the search is
// --semantic, with the search's filters, only for an empty first page whose
// status came from the config default and whose output can show the hint. A
// failed probe keeps the empty result. A hidden match replaces the every-word
// hint, whose advice it disproves.
func TestSearch_DefaultStatusHintRequests(t *testing.T) {
	const hit = `{"issue":{"id":1,"project_id":1,"uid":"01ARZ3NDEKTSV4RRFFQ69G5FAV","short_id":"abcd","qualified_id":"spoke-project#abcd","title":"a match","body":"matching issue body","status":"open","author":"tester","created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z","revision":1,"metadata":{}},"score":1,"matched_in":["title"]}`
	base := []string{"--json", "search", "--project", "spoke-project"}
	for _, tt := range []struct {
		name, config, query string
		args                []string
		calls               int32
		probe               url.Values // the probe's expected filters besides q
		next                []string   // flags after "kata search --status all" in the hint
		everyWord           bool       // expect only the every_word_required hint
	}{
		{name: "probe", config: "open", args: base, calls: 2,
			probe: url.Values{"status": {"closed"}, "limit": {"1"}, "mode": {"lexical"}}, next: []string{"--project", "spoke-project", "--json"}},
		{name: "closed default", config: "closed", args: base, calls: 2,
			probe: url.Values{"status": {"open"}, "limit": {"1"}, "mode": {"lexical"}}, next: []string{"--project", "spoke-project", "--json"}},
		{name: "keeps filters", config: "open", args: append(slices.Clone(base), "--semantic", "--limit", "5", "--include-deleted", "--label", "bug", "--no-label", "wont"), calls: 2,
			probe: url.Values{"status": {"closed"}, "limit": {"1"}, "mode": {"semantic"}, "include_deleted": {"true"}, "label": {"bug"}, "exclude_label": {"wont"}},
			next:  []string{"--project", "spoke-project", "--json", "--limit", "5", "--include-deleted", "--semantic", "--label", "bug", "--no-label", "wont"}},
		{name: "hybrid probes lexically", config: "open", args: append(slices.Clone(base), "--hybrid"), calls: 2,
			probe: url.Values{"status": {"closed"}, "limit": {"1"}, "mode": {"lexical"}}, next: []string{"--project", "spoke-project", "--json", "--hybrid"}},
		{name: "quiet json", config: "open", args: append(slices.Clone(base), "--quiet"), calls: 2,
			probe: url.Values{"status": {"closed"}, "limit": {"1"}, "mode": {"lexical"}}, next: []string{"--project", "spoke-project", "--json", "--quiet"}},
		{name: "no hidden match", config: "open", args: base, calls: 2, probe: url.Values{"status": {"closed"}, "limit": {"1"}, "mode": {"lexical"}}},
		{name: "probe failed", config: "open", args: base, calls: 2, probe: url.Values{"status": {"closed"}, "limit": {"1"}, "mode": {"lexical"}}},
		{name: "two words", config: "open", query: "needle thread", args: base, calls: 2,
			probe: url.Values{"status": {"closed"}, "limit": {"1"}, "mode": {"lexical"}}, next: []string{"--project", "spoke-project", "--json"}},
		{name: "two words no hidden match", config: "open", query: "needle thread", args: base, calls: 2,
			probe: url.Values{"status": {"closed"}, "limit": {"1"}, "mode": {"lexical"}}, everyWord: true},
		{name: "nonempty", config: "open", args: base, calls: 1},
		{name: "explicit status", config: "open", args: append(slices.Clone(base), "--status", "open"), calls: 1},
		{name: "default all", config: "all", args: base, calls: 1},
		{name: "no config", args: base, calls: 1},
		{name: "cursor", config: "open", args: append(slices.Clone(base), "--lexical", "--cursor", "next-page"), calls: 1},
		{name: "quiet text", config: "open", args: []string{"--quiet", "search", "--project", "spoke-project"}, calls: 1},
		{name: "quiet agent", config: "open", args: []string{"--quiet", "--agent", "search", "--project", "spoke-project"}, calls: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.query == "" {
				tt.query = "needle"
			}
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			if tt.config != "" {
				require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[search]\ndefault_status = '"+tt.config+"'\n"), 0o600))
			}
			var calls atomic.Int32
			server := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/health":
					_, _ = fmt.Fprint(w, `{"ok":true,"api_schema_version":"0.27.0"}`)
				case "/api/v1/projects/resolve":
					_, _ = fmt.Fprint(w, `{"project":{"id":1,"name":"spoke-project"}}`)
				case "/api/v1/projects/1/search":
					query := r.URL.Query()
					assert.Equal(t, tt.query, query.Get("q"))
					if calls.Add(1) == 1 {
						results := ""
						if tt.name == "nonempty" {
							results = hit
						}
						_, _ = fmt.Fprintf(w, `{"query":%q,"mode":"lexical","results":[%s]}`, tt.query, results)
						return
					}
					query.Del("q")
					assert.Equal(t, tt.probe, query)
					switch tt.name {
					case "probe failed":
						w.WriteHeader(http.StatusServiceUnavailable)
						_, _ = fmt.Fprint(w, `{"error":{"code":"unavailable","message":"search unavailable"}}`)
					case "no hidden match", "two words no hidden match":
						_, _ = fmt.Fprintf(w, `{"query":%q,"mode":"lexical","results":[]}`, tt.query)
					default:
						_, _ = fmt.Fprintf(w, `{"query":%q,"mode":"lexical","results":[%s]}`, tt.query, hit)
					}
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			out, stderr, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), server.URL), append(slices.Clone(tt.args), strings.Fields(tt.query)...)...)
			require.NoError(t, err, stderr)
			assert.Empty(t, stderr)
			assert.Equal(t, tt.calls, calls.Load())
			if tt.args[0] != "--json" {
				return
			}
			var got map[string]any
			require.NoError(t, json.Unmarshal([]byte(out), &got))
			if tt.everyWord {
				assert.Equal(t, []any{map[string]any{"code": "every_word_required", "message": "no issue contains every word; search again with fewer words"}}, got["hints"])
				return
			}
			if tt.next == nil {
				assert.NotContains(t, got, "hints")
				return
			}
			next := "kata search --status all " + strings.Join(tt.next, " ") + " -- " + tt.query
			if runtime.GOOS == "windows" {
				next = "& 'kata' 'search' '--status' 'all' '" + strings.Join(tt.next, "' '") + "' '--' '" + strings.Join(strings.Fields(tt.query), "' '") + "'"
			}
			hidden := tt.probe.Get("status")
			assert.Equal(t, []any{map[string]any{"code": "excluded_" + hidden, "message": "no " + tt.config + " issues match; [search].default_status hides " + hidden + " matches; see " + next, "next": next}}, got["hints"])
		})
	}
}
