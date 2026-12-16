package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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
	"go.kenn.io/kata/internal/db"
)

func TestSearch_ContinuationCommandKeepsQueryAndFilters(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	for _, title := range []string{"inventory export first", "inventory export second", "inventory export third"} {
		ref := createIssue(t, env, pid, title)
		runCLI(t, env, dir, "label", "add", ref, "bug")
		runCLI(t, env, dir, "label", "add", ref, "ui")
		runCLI(t, env, dir, "label", "add", ref, "wont")
	}
	createIssue(t, env, pid, "inventory export distractor")
	workspace := filepath.Join(t.TempDir(), "reader's workspace")
	require.NoError(t, os.Mkdir(workspace, 0o700))
	t.Chdir(t.TempDir())
	ctx := contextWithBaseURL(t.Context(), env.URL)
	out, stderr, err := executeRootCapture(t, ctx, "search", "--project", "kata", "--workspace", workspace, "--lexical", "--status", "open", "--limit", "1", "--include-deleted", "--label", "bug", "--label", "ui", "--no-label", `"wont,fix"`, "--no-label", ",excluded", "--", "inventory", "--export")
	require.NoError(t, err, stderr)
	assert.Contains(t, out, "inventory export first")
	for _, title := range []string{"inventory export second", "inventory export third"} {
		_, command, ok := strings.Cut(stderr, "search results are incomplete; continue with ")
		require.True(t, ok, stderr)
		command, _, _ = strings.Cut(command, "\n")
		out, stderr, err = executeRootCapture(t, ctx, retryShellArgs(t, command)...)
		require.NoError(t, err, stderr)
		assert.Contains(t, out, title)
		assert.NotContains(t, out, "distractor")
		assert.Equal(t, 1, strings.Count(out, "inventory export"))
	}
}

func TestSearch_ContinuationRendering(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    outputMode
		quiet   bool
		body    string
		wantErr string
		wantOut string
	}{
		{"complete", outputHuman, false, `{"complete":true,"results":[]}`, "", ""},
		{"no cursor", outputHuman, false, `{"complete":false,"results":[]}`, "search results are incomplete\n", ""},
		{"quiet", outputHuman, true, `{"complete":false,"next_cursor":"next","results":[]}`, "", ""},
		{"json", outputJSON, false, `{"complete":false,"next_cursor":"next","results":[]}`, "", ""},
		{"agent", outputAgent, false, `{"complete":false,"next_cursor":"next","results":[]}`, "", "next_cursor=next"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetFlags(t)
			flags.Mode, flags.Quiet = tc.mode, tc.quiet
			cmd := newSearchCmd()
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
func renderSearch(t *testing.T, mode outputMode, body string) string {
	t.Helper()
	return renderSearchIn(t, mode, body, "")
}

// renderSearchIn is renderSearch for a search run inside the named project,
// which decides whether a closed row's successor prints bare or qualified.
func renderSearchIn(t *testing.T, mode outputMode, body, project string) string {
	t.Helper()
	resetFlags(t)
	flags.Mode = mode
	cmd := &cobra.Command{}
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	require.NoError(t, printSearchResults(cmd, []byte(body), project))
	return buf.String()
}

func TestSearchShowsWebURLs(t *testing.T) {
	body := `{"query":"test","mode":"semantic","results":[{"issue":{"id":0,"short_id":"abc1","title":"remote","status":"open"},"web_url":"https://hub.example/kata?issue=abc1","score":0.9,"matched_in":["semantic"]},{"issue":{"id":2,"short_id":"abc2","title":"local","status":"open"},"web_url":"https://spoke.example/kata?issue=abc2","score":0.8,"matched_in":["semantic"]}]}`
	for _, mode := range []outputMode{outputHuman, outputAgent} {
		out := renderSearch(t, mode, body)
		require.Contains(t, out, "https://hub.example/kata?issue=abc1")
		require.Contains(t, out, "https://spoke.example/kata?issue=abc2")
	}
}

// TestSearch_OutputsShortIDNotNumber pins the JSON wire shape: each search
// result's nested issue carries short_id; the legacy `number` field is gone.
func TestSearch_OutputsShortIDNotNumber(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	createIssue(t, env, pid, "matchable title")

	out, err := runCmdOutput(t, env, "--workspace", dir, "--json", "search", "matchable")
	require.NoError(t, err)
	var got struct {
		Results []struct {
			Issue map[string]any `json:"issue"`
		} `json:"results"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.NotEmpty(t, got.Results)
	issue := got.Results[0].Issue
	_, hasShort := issue["short_id"]
	_, hasNumber := issue["number"]
	assert.True(t, hasShort, "short_id missing from search hit: %v", issue)
	assert.False(t, hasNumber, "number still present in search hit: %v", issue)
}

func TestSearch_ReturnsMatchedIssues(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	createIssue(t, env, pid, "fix login crash on Safari")
	createIssue(t, env, pid, "unrelated issue")

	out := runCLI(t, env, dir, "search", "login Safari")
	assert.Contains(t, out, "fix login crash on Safari")
	assert.NotContains(t, out, "unrelated issue")
}

func TestSearch_AgentOutputEmptyEmitsOnlyHeader(t *testing.T) {
	env, dir, _ := setupCLIWorkspace(t)

	out, stderr, err := runCLIWithErr(t, env, dir, "--agent", "search", "login")

	require.NoError(t, err)
	assert.Empty(t, stderr)
	assert.Equal(t, "OK search count=0 query=login mode=lexical complete=true\n", out)
}

// Lexical search returns only issues that contain every word. An agent that
// adds context words to its query gets nothing back and files a duplicate, so
// an empty multi-word search says why on stderr.
func TestSearch_EmptyMultiWordSearchHintsEveryWordMustMatch(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	createIssue(t, env, pid, "paginate drops the last partial page")
	const hint = "Hint: no issue contains every word; search again with fewer words\n"

	out, stderr, err := runCLIWithErr(t, env, dir, "--agent", "search", "paginate inventory")
	require.NoError(t, err)
	assert.Equal(t, "OK search count=0 query=\"paginate inventory\" mode=lexical complete=true\n", out)
	assert.Equal(t, hint, stderr)

	out, stderr, err = runCLIWithErr(t, env, dir, "search", "paginate", "inventory")
	require.NoError(t, err)
	assert.Equal(t, "no matches\n", out)
	assert.True(t, strings.HasPrefix(stderr, hint))

	_, stderr, err = runCLIWithErr(t, env, dir, "--quiet", "search", "paginate inventory")
	require.NoError(t, err)
	assert.Empty(t, stderr, "--quiet suppresses hints")

	out, stderr, err = runCLIWithErr(t, env, dir, "--agent", "search", "paginate partial")
	require.NoError(t, err)
	assert.Contains(t, out, "count=1")
	assert.Empty(t, stderr, "a search with results needs no hint")
}

func TestSearch_EmptyQueryIsValidationError(t *testing.T) {
	f := newCLIFixture(t)
	_ = requireCLIError(t, f.execute("search", "  "), ExitValidation)
}

func TestSearch_JSONEmptyMultiWordHint(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	createIssue(t, env, pid, "inventory export stalls")
	out, stderr, err := runCLIWithErr(t, env, dir, "--json", "search", "paginate inventory")
	require.NoError(t, err, stderr)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Equal(t, []any{map[string]any{"code": "every_word_required", "message": "no issue contains every word; search again with fewer words"}}, got["hints"])
	assert.NotContains(t, stderr, "Hint:")
}

func TestSearch_EmptyContinuationHasNoHint(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	var ids []int64
	for _, title := range []string{"inventory export stalls", "inventory export retries"} {
		issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Author: "tester", Title: title})
		require.NoError(t, err)
		ids = append(ids, issue.ID)
	}
	out, _, err := runCLIWithErr(t, env, dir, "--json", "search", "--lexical", "--limit", "1", "inventory export")
	require.NoError(t, err)
	var first map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &first))
	require.NotEmpty(t, first["next_cursor"])
	for _, id := range ids {
		_, _, _, err := env.DB.EditIssue(t.Context(), db.EditIssueParams{IssueID: id, Title: new("unrelated"), Actor: "tester"})
		require.NoError(t, err)
	}
	out, _, err = runCLIWithErr(t, env, dir, "--json", "search", "--lexical", "--limit", "1", "--cursor", first["next_cursor"].(string), "inventory export")
	require.NoError(t, err)
	var continued map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &continued))
	assert.Empty(t, continued["results"])
	assert.NotContains(t, continued, "hints")
}

// TestSearch_UnquotedMultiTerm verifies that `kata search login Safari`
// (no quotes) joins the args with spaces and matches the same way as the
// quoted form. Required by the BM25 implicit-AND contract.
func TestSearch_UnquotedMultiTerm(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	createIssue(t, env, pid, "fix login crash on Safari")
	createIssue(t, env, pid, "unrelated issue")

	out := runCLI(t, env, dir, "search", "login", "Safari")
	assert.Contains(t, out, "fix login crash on Safari")
	assert.NotContains(t, out, "unrelated issue")
}

// TestSearchHumanBaselineLexicalUnchanged pins that plain lexical output (the
// unconfigured daemon, auto-with-embeddings-off, and explicit --lexical) stays
// byte-identical to today: no mode header, %.2f scores.
func TestSearchHumanBaselineLexicalUnchanged(t *testing.T) {
	body := `{"query":"login","mode":"lexical","results":[
	  {"issue":{"short_id":"abc4","title":"Fix login","status":"open"},"score":1.23,"matched_in":["title"]}]}`
	out := renderSearch(t, outputHuman, body)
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
	out := renderSearch(t, outputHuman, body)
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
	out := renderSearch(t, outputHuman, body)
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
	out := renderSearch(t, outputAgent, body)
	if !strings.Contains(out, "OK search count=1 query=login mode=lexical") {
		t.Fatalf("agent header order wrong:\n%s", out)
	}
}

func TestSearchAgentIncludesBoundedTaskContext(t *testing.T) {
	body := `{"query":"needle","mode":"lexical","results":[
	  {"issue":{"short_id":"abc4","title":"Investigate the worker","body":"zero one two three four five six seven eight nine ten eleven twelve thirteen fourteen needle nearby context sixteen seventeen eighteen nineteen twenty twenty-one twenty-two twenty-three twenty-four twenty-five twenty-six twenty-seven twenty-eight twenty-nine thirty thirty-one thirty-two thirty-three distant-tail","status":"open","owner":"alice","priority":2,"revision":7},"score":1.2,"matched_in":["body"]}]}`
	out := renderSearch(t, outputAgent, body)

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
		_, err := runCmdOutput(t, nil, args...)
		_ = requireCLIError(t, err, ExitValidation)
	}
}

// TestSearchHumanDegradedLexicalKeepsTwoDecimals pins that degraded-lexical
// results (BM25 scores) keep %.2f — only hybrid/semantic use %.4f.
func TestSearchHumanDegradedLexicalKeepsTwoDecimals(t *testing.T) {
	body := `{"query":"login","mode":"lexical","degraded":true,"degraded_reason":"embedder unreachable","results":[
	  {"issue":{"short_id":"abc4","title":"Fix login","status":"open"},"score":2.5,"matched_in":["title"]}]}`
	out := renderSearch(t, outputHuman, body)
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
	out := renderSearch(t, outputHuman, body)
	if strings.Contains(out, "# mode=") {
		t.Fatalf("empty mode must not print a header:\n%s", out)
	}
	if !strings.Contains(out, "1.23") {
		t.Fatalf("empty mode must render lexical %%.2f rows:\n%s", out)
	}
}

// TestSearch_RepeatedLabelFiltersRequireEveryLabel mirrors
// TestList_RepeatedLabelFiltersRequireEveryLabel: repeated --label flags on
// `kata search` must AND together, matching only issues carrying every
// named label.
func TestSearch_RepeatedLabelFiltersRequireEveryLabel(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	alphaOnly := createIssue(t, env, pid, "sprocket alpha only")
	alphaBeta := createIssue(t, env, pid, "sprocket alpha beta")
	runCLI(t, env, dir, "label", "add", alphaOnly, "alpha")
	runCLI(t, env, dir, "label", "add", alphaBeta, "alpha")
	runCLI(t, env, dir, "label", "add", alphaBeta, "beta")

	out := runCLI(t, env, dir, "search", "sprocket", "--label", "alpha", "--label", "beta")
	assert.Contains(t, out, "sprocket alpha beta")
	assert.NotContains(t, out, "sprocket alpha only")
}

// TestSearch_RepeatedNoLabelFiltersExcludeEveryLabel mirrors
// TestList_RepeatedNoLabelFiltersExcludeEveryLabel: repeated --no-label
// flags on `kata search` exclude any issue carrying any named label.
func TestSearch_RepeatedNoLabelFiltersExcludeEveryLabel(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	alpha := createIssue(t, env, pid, "widget alpha candidate")
	beta := createIssue(t, env, pid, "widget beta candidate")
	createIssue(t, env, pid, "widget plain candidate")
	runCLI(t, env, dir, "label", "add", alpha, "alpha")
	runCLI(t, env, dir, "label", "add", beta, "beta")

	out := runCLI(t, env, dir, "search", "widget", "--no-label", "alpha", "--no-label", "beta")
	assert.Contains(t, out, "widget plain candidate")
	assert.NotContains(t, out, "widget alpha candidate")
	assert.NotContains(t, out, "widget beta candidate")
}

// TestSearch_RejectsNonPositiveLimit covers hammer-test #5: --limit
// 0/-1 used to be silently treated as "no limit" because
// the request only set the param when limit > 0. Now mirrors
// list/ready/events/daemon-logs validation.
func TestSearch_RejectsNonPositiveLimit(t *testing.T) {
	for _, lim := range []string{"0", "-1"} {
		_, err := runCmdOutput(t, nil, "search", "x", "--limit", lim)
		_ = requireCLIError(t, err, ExitValidation)
	}
}

func TestSearchCredentialFallbackIsSilentButLabeled(t *testing.T) {
	for _, mode := range []outputMode{outputHuman, outputAgent, outputJSON} {
		t.Run(string(mode), func(t *testing.T) {
			resetFlags(t)
			flags.Mode = mode
			cmd := &cobra.Command{}
			var out, stderr bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&stderr)
			body := `{"query":"credential","mode":"lexical","degraded":true,"degraded_reason":"semantic search unavailable: no embedding API key (env EXAMPLE_KEY is unset)","results":[]}`
			require.NoError(t, printSearchResults(cmd, []byte(body), ""))
			assert.Empty(t, stderr.String())
			assert.Contains(t, out.String(), "EXAMPLE_KEY")
			if mode == outputHuman {
				assert.Contains(t, out.String(), "# mode=lexical degraded:")
			} else {
				assert.Contains(t, out.String(), "degraded")
			}
		})
	}
}

func TestSearchPlainLexicalHasNoFallbackWarning(t *testing.T) {
	resetFlags(t)
	flags.Mode = outputHuman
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
		name                                            string
		flags                                           []string
		want, configured, remote, missingHeader, cursor bool
	}{
		{name: "human", want: true},
		{name: "quiet", flags: []string{"--quiet"}},
		{name: "agent", flags: []string{"--agent"}},
		{name: "explicit", flags: []string{"--lexical"}, want: true},
		{name: "json", flags: []string{"--json"}, want: true},
		{name: "configured", flags: []string{"--lexical", "--json"}, configured: true},
		{name: "remote", flags: []string{"--json"}, remote: true},
		{name: "missing header", missingHeader: true},
		{name: "continuation", flags: []string{"--lexical"}, cursor: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, dir, pid := setupCLIWorkspace(t)
			createIssue(t, env, pid, "login crash")
			if tc.missingHeader || tc.configured {
				upstream := env.URL
				proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					req, err := http.NewRequestWithContext(r.Context(), r.Method, upstream+r.URL.RequestURI(), r.Body) // #nosec G704 -- fixed loopback test daemon
					require.NoError(t, err)
					req.Header = r.Header.Clone()
					response, err := env.HTTP.Do(req) // #nosec G704 -- fixed loopback test daemon
					require.NoError(t, err)
					defer func() { _ = response.Body.Close() }()
					for name, values := range response.Header {
						if strings.EqualFold(name, "X-Kata-Embeddings-Configured") {
							continue
						}
						for _, value := range values {
							w.Header().Add(name, value)
						}
					}
					if tc.configured {
						w.Header().Set("X-Kata-Embeddings-Configured", "true")
					}
					w.WriteHeader(response.StatusCode)
					_, err = io.Copy(w, response.Body)
					require.NoError(t, err)
				}))
				t.Cleanup(proxy.Close)
				env.URL = proxy.URL
			}
			args := append([]string{"search", "login"}, tc.flags...)
			if tc.cursor {
				createIssue(t, env, pid, "login crash again")
				first, _, err := runCLIWithErr(t, env, dir, "search", "login", "--lexical", "--json", "--limit", "1")
				require.NoError(t, err)
				var page struct {
					NextCursor string `json:"next_cursor"`
				}
				require.NoError(t, json.Unmarshal([]byte(first), &page))
				require.NotEmpty(t, page.NextCursor)
				args = append(args, "--cursor", page.NextCursor)
			}
			run := func(args []string) (string, string, error) {
				if !tc.remote {
					return runCLIWithErr(t, env, dir, args...)
				}
				t.Chdir(dir)
				t.Setenv("KATA_SERVER", "")
				require.NoError(t, os.WriteFile(filepath.Join(dir, ".kata.local.toml"), []byte(fmt.Sprintf("version = 1\n[server]\nurl = %q\n", env.URL)), 0600))
				resetFlags(t)
				cmd := newRootCmd()
				var out, stderr bytes.Buffer
				cmd.SetOut(&out)
				cmd.SetErr(&stderr)
				cmd.SetArgs(append([]string{"--workspace", dir}, args...))
				err := cmd.ExecuteContext(t.Context())
				return out.String(), stderr.String(), err
			}
			out, stderr, err := run(args)
			require.NoError(t, err)
			require.Contains(t, out, "login crash")
			if tc.want {
				require.Equal(t, hint, stderr)
			} else {
				require.Empty(t, stderr)
			}
		})
	}
}

func TestSearchDefaultStatus(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		args         []string
		wantOpen     bool
		wantClosed   bool
		wantErr      string
	}{
		{name: "no config", wantOpen: true, wantClosed: true},
		{name: "default open", config: "[search]\ndefault_status = 'open'", wantOpen: true},
		{name: "default closed", config: "[search]\ndefault_status = 'closed'", wantClosed: true},
		{name: "default all", config: "[search]\ndefault_status = 'all'", wantOpen: true, wantClosed: true},
		{name: "flag all overrides", config: "[search]\ndefault_status = 'open'", args: []string{"--status", "all"}, wantOpen: true, wantClosed: true},
		{name: "flag closed overrides", config: "[search]\ndefault_status = 'open'", args: []string{"--status", "closed"}, wantClosed: true},
		{name: "invalid default", config: "[search]\ndefault_status = 'bogus'", wantErr: "search.default_status must be open, closed or all"},
		{name: "explicit status skips invalid default", config: "[search]\ndefault_status = 'bogus'", args: []string{"--status", "open"}, wantOpen: true},
		{name: "invalid flag", args: []string{"--status", "bogus"}, wantErr: "--status must be open, closed or all"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, dir, pid := setupCLIWorkspace(t)
			if tc.config != "" {
				require.NoError(t, os.WriteFile(filepath.Join(env.Home, "config.toml"), []byte(tc.config), 0o600))
			}
			createIssue(t, env, pid, "needle still open")
			closedRef := createIssue(t, env, pid, "needle already closed")
			runCLI(t, env, dir, "close", closedRef, "--done", "--message", "finished the example work for this fixture", "--commit", "deadbeef")
			args := append([]string{"search", "needle", "--json"}, tc.args...)
			out, _, err := runCLIWithErr(t, env, dir, args...)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantOpen, strings.Contains(out, "needle still open"), out)
			assert.Equal(t, tc.wantClosed, strings.Contains(out, "needle already closed"), out)
		})
	}
}

func TestSearch_ContinuationKeepsEffectiveStatus(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		args         []string
		want         string
	}{
		{name: "config default", config: "[search]\ndefault_status = 'open'", want: "--status open"},
		{name: "explicit all over config", config: "[search]\ndefault_status = 'open'", args: []string{"--status", "all"}, want: "--status all"},
		{name: "no status", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, dir, pid := setupCLIWorkspace(t)
			if tc.config != "" {
				require.NoError(t, os.WriteFile(filepath.Join(env.Home, "config.toml"), []byte(tc.config), 0o600))
			}
			for _, title := range []string{"paging first", "paging second"} {
				createIssue(t, env, pid, title)
			}
			args := append([]string{"search", "paging", "--lexical", "--limit", "1"}, tc.args...)
			_, stderr, err := runCLIWithErr(t, env, dir, args...)
			require.NoError(t, err, stderr)
			_, command, ok := strings.Cut(stderr, "continue with ")
			require.True(t, ok, stderr)
			command, _, _ = strings.Cut(command, "\n")
			// Windows prints a PowerShell command; compare the arguments it passes.
			command = strings.Join(retryShellArgs(t, command), " ")
			if tc.want == "" {
				assert.NotContains(t, command, "--status")
			} else {
				assert.Contains(t, command, tc.want)
			}
		})
	}
}

// An empty first page narrowed by [search].default_status names the hidden
// status, and its retry finds the issue the default hid.
func TestSearch_DefaultStatusHint(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	require.NoError(t, os.WriteFile(filepath.Join(env.Home, "config.toml"), []byte("[search]\ndefault_status = 'open'\n"), 0o600))
	ref := createIssue(t, env, pid, "needle hidden match")
	runCLI(t, env, dir, "close", ref, "--done", "--message", "finished the example work for this fixture", "--commit", "deadbeef")
	out, stderr, err := runCLIWithErr(t, env, dir, "search", "needle", "--json")
	require.NoError(t, err, stderr)
	var got struct {
		Results []any     `json:"results"`
		Hints   []cliHint `json:"hints"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Empty(t, got.Results)
	require.Len(t, got.Hints, 1)
	assert.Equal(t, cliHint{Code: "excluded_closed", Message: "no open issues match; [search].default_status hides closed matches; see " + got.Hints[0].Next, Next: got.Hints[0].Next}, got.Hints[0])
	out, stderr, err = runCLIWithErr(t, env, dir, retryShellArgs(t, got.Hints[0].Next)...)
	require.NoError(t, err, stderr)
	assert.Contains(t, out, "needle hidden match")

	_, stderr, err = runCLIWithErr(t, env, dir, "--agent", "search", "needle")
	require.NoError(t, err)
	assert.Equal(t, "Hint: "+strings.Replace(got.Hints[0].Message, "--json", "--agent", 1)+"\n", stderr)

	// Human output may also carry the search-by-meaning setup hint.
	_, stderr, err = runCLIWithErr(t, env, dir, "search", "needle")
	require.NoError(t, err)
	assert.Contains(t, stderr, "Hint: "+strings.NewReplacer(" --json", "", " '--json'", "").Replace(got.Hints[0].Message)+"\n")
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
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			out, stderr, err := executeRootCapture(t, contextWithBaseURL(t.Context(), server.URL), append(slices.Clone(tt.args), strings.Fields(tt.query)...)...)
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

func TestSearchAll(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	first := createIssue(t, env, pid, "history one")
	other, err := env.DB.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	second := createIssue(t, env, other.ID, "history two")
	t.Chdir(t.TempDir())
	ctx := contextWithBaseURL(t.Context(), env.URL)
	out, stderr, err := executeRootCapture(t, ctx, "search", "history", "--lexical", "--all", "--limit", "1", "--agent")
	require.NoError(t, err, stderr)
	assert.Contains(t, out, "issue=kata#"+first)
	out, stderr, err = executeRootCapture(t, ctx, "search", "history", "--lexical", "--all", "--limit", "1")
	require.NoError(t, err, stderr)
	assert.Contains(t, out, "kata#"+first)
	_, command, ok := strings.Cut(stderr, "search results are incomplete; continue with ")
	require.True(t, ok, stderr)
	command, _, _ = strings.Cut(command, "\n")
	out, stderr, err = executeRootCapture(t, ctx, retryShellArgs(t, command)...)
	require.NoError(t, err, stderr)
	assert.Contains(t, out, "other-project#"+second)

	out, stderr, err = executeRootCapture(t, ctx, "search", "history", "--lexical", "--all", "--json")
	require.NoError(t, err, stderr)
	var page struct {
		Results []struct {
			QualifiedID string   `json:"qualified_id"`
			ProjectName string   `json:"project_name"`
			Issue       db.Issue `json:"issue"`
		} `json:"results"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &page))
	require.Len(t, page.Results, 2)
	assert.Equal(t, "other-project#"+second, page.Results[1].QualifiedID)
	assert.Equal(t, other.Name, page.Results[1].ProjectName)
	assert.Equal(t, other.UID, page.Results[1].Issue.ProjectUID)

	runCLI(t, env, dir, "close", first, "--done", "--message", "finished the example work for this fixture", "--commit", "deadbeef")
	require.NoError(t, os.WriteFile(filepath.Join(env.Home, "config.toml"), []byte("[search]\ndefault_status = 'open'\n"), 0o600))
	_, stderr, err = executeRootCapture(t, ctx, "search", "history one", "--lexical", "--all")
	require.NoError(t, err)
	_, command, ok = strings.Cut(stderr, "see ")
	require.True(t, ok, stderr)
	command, _, _ = strings.Cut(command, "\n")
	assert.Contains(t, strings.Join(retryShellArgs(t, command), " "), "--status all")
	assert.Contains(t, stderr, "--all")
}

func TestSearchAllValidation(t *testing.T) {
	ctx := t.Context()
	for _, args := range [][]string{{}, {"--lexical", "--project", "kata"}, {"--lexical", "--workspace", t.TempDir()}} {
		_, _, err := executeRootCapture(t, ctx, append([]string{"search", "history", "--all"}, args...)...)
		if len(args) > 1 {
			require.ErrorContains(t, err, "--all is mutually exclusive")
		} else {
			require.ErrorContains(t, err, "--all requires --lexical")
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/health", r.URL.Path)
		_, _ = io.WriteString(w, `{"ok":true,"api_schema_version":"0.138.0"}`)
	}))
	t.Cleanup(server.Close)
	_, _, err := executeRootCapture(t, contextWithBaseURL(t.Context(), server.URL), "search", "history", "--all", "--lexical")
	require.ErrorContains(t, err, "requires daemon API 0.139.0 or newer")
}
