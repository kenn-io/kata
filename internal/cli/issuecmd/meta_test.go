package issuecmd

import (
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestMetaGetUsesMetadataEndpoint(t *testing.T) {
	var metadataCalls atomic.Int64
	var showCalls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/resolve":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"project":{"id":7,"name":"example-project"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/7/issues/abc4/metadata":
			metadataCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"issue":{"short_id":"abc4","metadata":{"custom":{"nested":[1,true,"x"]}},"revision":4}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/7/issues/abc4":
			showCalls.Add(1)
			http.Error(w, "show route must not be used", http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	stdout, stderr, err := clitest.ExecuteRootCapture(t,
		clitest.ContextWithBaseURL(t.Context(), server.URL),
		"--json", "--project", "example-project", "meta", "get", "abc4")
	require.NoError(t, err, stderr)
	assert.JSONEq(t,
		`{"kata_api_version":1,"ref":"abc4","revision":4,"metadata":{"custom":{"nested":[1,true,"x"]}}}`,
		stdout)
	assert.Equal(t, int64(1), metadataCalls.Load())
	assert.Equal(t, int64(0), showCalls.Load())
}

func TestMetaSetStoresJSONStringAndGetReturnsValue(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "metadata string issue")

	out := clitest.RunCLI(t, env, dir, "meta", "set", ref, "work.attention", "needs-human")
	assert.Contains(t, out, "set")
	assert.Contains(t, out, ref)
	assert.Contains(t, out, "work.attention")
	assert.Contains(t, out, "rev-2")

	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{"work.attention":"needs-human"}`, string(issue.Issue.Metadata))

	getOut := clitest.RunCLI(t, env, dir, "meta", "get", ref, "work.attention")
	assert.Equal(t, "needs-human", getOut)
}

func TestMetaAttentionValues(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "attention issue")
	_, stderr, err := clitest.RunCLIWithErr(t, env, dir, "meta", "set", ref, "work.attention", "working")
	_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, stderr, "ok, needs-human, stuck")
	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	assert.JSONEq(t, `{}`, string(issue.Issue.Metadata))

	_, stderr, err = clitest.RunCLIWithErr(t, env, dir, "create", "invalid attention", "--meta", "work.attention=working")
	_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, stderr, "ok, needs-human, stuck")
	issues, err := env.DB.ListIssues(t.Context(), db.ListIssuesParams{ProjectID: pid})
	require.NoError(t, err)
	assert.Len(t, issues, 1)
}

func TestMetaPRState(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "pull request")
	for _, args := range [][]string{
		{"create", "invalid state", "--meta", "work.pr_state=approved"},
		{"meta", "set", ref, "work.pr_state", "approved"},
		{"meta", "set", ref, "work.pr_state", "null", "--json-value"},
	} {
		_, stderr, err := clitest.RunCLIWithErr(t, env, dir, args...)
		_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
		assert.Contains(t, stderr, "open, merged, closed")
	}

	clitest.RunCLI(t, env, dir, "meta", "set", ref, "work.pr_url", "opaque")
	clitest.RunCLI(t, env, dir, "meta", "set", ref, "work.pr_state", "merged")
	assert.Contains(t, clitest.RunCLI(t, env, dir, "list", "--status", "open", "--meta", "work.pr_state=merged"), ref)
	clitest.RunCLI(t, env, dir, "meta", "unset", ref, "work.pr_state")
	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	assert.JSONEq(t, `{"work.pr_url":"opaque"}`, string(issue.Issue.Metadata))
}

func TestMetaSetJSONValueObjectRoundTrips(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "metadata object issue")

	clitest.RunCLI(t, env, dir, "meta", "set", "--json-value", ref, "work.state", `{"attention":"ok","count":2}`)

	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{"work.state":{"attention":"ok","count":2}}`, string(issue.Issue.Metadata))

	out := clitest.RunCLI(t, env, dir, "meta", "get", "--json", ref, "work.state")
	assert.JSONEq(t, fmt.Sprintf(
		`{"kata_api_version":1,"ref":%q,"revision":2,"key":"work.state","value":{"attention":"ok","count":2}}`,
		ref), out)
}

func TestMetaSetJSONValueRejectsInvalidJSONClientSide(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "invalid json metadata issue")

	_, stderr, err := clitest.RunCLIWithErr(t, env, dir, "meta", "set", "--json-value", ref, "work.state", `{"broken"`)
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Equal(t, cli.KindValidation, ce.Kind)
	assert.Contains(t, stderr, "invalid JSON")

	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	assert.JSONEq(t, `{}`, string(issue.Issue.Metadata))
}

func TestMetaSetJSONValueRejectsNullWithUnsetHint(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "null metadata issue")

	_, stderr, err := clitest.RunCLIWithErr(t, env, dir, "meta", "set", "--json-value", ref, "work.state", `null`)
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Equal(t, cli.KindValidation, ce.Kind)
	assert.Contains(t, stderr, "use `kata meta unset`")

	_, stderr, err = clitest.RunCLIWithErr(t, env, dir, "meta", "set", "--json-value", ref, "work.attention", `null`)
	_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, stderr, "ok, needs-human, stuck")
	assert.Contains(t, stderr, "use `kata meta unset`")
}

func TestMetaUnsetRemovesKey(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "unset metadata issue")

	clitest.RunCLI(t, env, dir, "meta", "set", ref, "work.branch", "feature/example")
	out := clitest.RunCLI(t, env, dir, "meta", "unset", ref, "work.branch")
	assert.Contains(t, out, "unset")
	assert.Contains(t, out, "work.branch")
	assert.Contains(t, out, "rev-3")

	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	assert.JSONEq(t, `{}`, string(issue.Issue.Metadata))
}

func TestMetaGetEmptyAndMissingKey(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "empty metadata issue")

	out := clitest.RunCLI(t, env, dir, "meta", "get", ref)
	assert.Contains(t, out, "no metadata")

	for _, mode := range []string{"human", "agent", "json"} {
		t.Run(mode, func(t *testing.T) {
			args := []string{"meta", "get", ref, "work.missing"}
			if mode != "human" {
				args = append(args, "--"+mode)
			}
			stdout, stderr, err := clitest.RunCLIWithErr(t, env, dir, args...)
			require.NoError(t, err, stderr)
			switch mode {
			case "human":
				assert.Empty(t, stdout)
			case "agent":
				assert.Equal(t, fmt.Sprintf("OK meta get %s count=0 revision=rev-1\n", ref), stdout)
			case "json":
				assert.JSONEq(t, fmt.Sprintf(`{"kata_api_version":1,"ref":%q,"revision":1,"key":"work.missing","value":null}`, ref), stdout)
			}
		})
	}

	_, _, err := clitest.RunCLIWithErr(t, env, dir, "meta", "get", "zzzz", "work.missing")
	ce := clitest.RequireCLIError(t, err, cli.ExitNotFound)
	assert.Equal(t, cli.KindNotFound, ce.Kind)
}

func TestMetaSetBooleanHint(t *testing.T) {
	env, dir, _, ref := clitest.SetupWorkspaceWithIssue(t, "boolean metadata")
	for _, tc := range []struct{ key, value string }{
		{"someday", "true"},
		{"notify_on_unblock", "false"},
		{"someday", "yes"},
	} {
		_, stderr, err := clitest.RunCLIWithErr(t, env, dir, "meta", "set", ref, tc.key, tc.value)
		ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
		assert.Equal(t, "invalid_metadata_value", ce.Code)
		assert.Contains(t, stderr, "use true --json-value or false --json-value\n")
	}

	for _, args := range [][]string{
		{ref, "work.attention", "true"},
		{ref, "someday", "1", "--json-value"},
	} {
		_, stderr, err := clitest.RunCLIWithErr(t, env, dir, append([]string{"meta", "set"}, args...)...)
		ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
		assert.Equal(t, "invalid_metadata_value", ce.Code)
		assert.NotContains(t, stderr, "--json-value")
	}
}

func TestMetaReservedKeyRejectionSurfacesValidation(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "reserved metadata issue")

	_, stderr, err := clitest.RunCLIWithErr(t, env, dir, "meta", "set", ref, "scheduled_on", "not-a-date")
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Equal(t, cli.KindValidation, ce.Kind)
	assert.Contains(t, stderr, "invalid_metadata_value")
}

func TestMetaIfMatchStaleRevisionConflictsAndCorrectRevisionSucceeds(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "if match metadata issue")

	_, stderr, err := clitest.RunCLIWithErr(t, env, dir, "meta", "set", "--if-match", "rev-99", ref, "work.attention", "ok")
	ce := clitest.RequireCLIError(t, err, cli.ExitConfirm)
	assert.Equal(t, cli.KindConfirm, ce.Kind)
	assert.Contains(t, stderr, "revision conflict")

	out := clitest.RunCLI(t, env, dir, "meta", "set", "--if-match", "1", ref, "work.attention", "ok")
	assert.Contains(t, out, "rev-2")
}

func TestMetaIfMatchRejectsOwnerHandoffAfterStatusRead(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "dispatcher work")
	statusJSON := clitest.RunCLI(t, env, dir, "--json", "status", ref)
	var status struct {
		Revision int64 `json:"revision"`
	}
	require.NoError(t, json.Unmarshal([]byte(statusJSON), &status))
	require.Positive(t, status.Revision)

	clitest.RunCLIAs(t, env, dir, "worker-a", "claim", ref)
	clitest.RunCLIAs(t, env, dir, "worker-b", "claim", "--force", ref)
	clitest.RunCLIAs(t, env, dir, "worker-a", "claim", "--force", ref)
	before, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: pid, Limit: 100})
	require.NoError(t, err)

	_, stderr, err := clitest.RunCLIWithErr(t, env, dir, "meta", "set", "--if-match",
		fmt.Sprint(status.Revision), ref, "work.attention", "ok")
	ce := clitest.RequireCLIError(t, err, cli.ExitConfirm)
	assert.Equal(t, cli.KindConfirm, ce.Kind)
	assert.Contains(t, stderr, "revision conflict")
	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	assert.JSONEq(t, `{}`, string(issue.Issue.Metadata))
	after, err := env.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: pid, Limit: 100})
	require.NoError(t, err)
	assert.Len(t, after, len(before))
}

func TestMetaSetIfMatchEmptyValueRejectedAsMalformed(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "if match empty value issue")

	_, stderr, err := clitest.RunCLIWithErr(t, env, dir, "meta", "set", "--if-match", "", ref, "work.attention", "ok")
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Equal(t, cli.KindValidation, ce.Kind)
	assert.Contains(t, stderr, "--if-match")

	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	assert.JSONEq(t, `{}`, string(issue.Issue.Metadata))
}

func TestMetaSetIfMatchWhitespaceValueRejectedAsMalformed(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "if match whitespace value issue")

	_, stderr, err := clitest.RunCLIWithErr(t, env, dir, "meta", "set", "--if-match", "   ", ref, "work.attention", "ok")
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Equal(t, cli.KindValidation, ce.Kind)
	assert.Contains(t, stderr, "--if-match")

	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	assert.JSONEq(t, `{}`, string(issue.Issue.Metadata))
}

func TestMetaUnsetIfMatchEmptyValueRejectedAsMalformed(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "if match empty value unset issue")
	clitest.RunCLI(t, env, dir, "meta", "set", ref, "work.branch", "feature/example")

	_, stderr, err := clitest.RunCLIWithErr(t, env, dir, "meta", "unset", "--if-match", "", ref, "work.branch")
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Equal(t, cli.KindValidation, ce.Kind)
	assert.Contains(t, stderr, "--if-match")

	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{"work.branch":"feature/example"}`, string(issue.Issue.Metadata))
}

func TestMetaSetIfMatchAbsentStillUnconditional(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "if match absent issue")

	out := clitest.RunCLI(t, env, dir, "meta", "set", ref, "work.attention", "ok")
	assert.Contains(t, out, "rev-2")

	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{"work.attention":"ok"}`, string(issue.Issue.Metadata))
}

func TestMetaSetIfAbsentUsesConflictExitAndPreservesCurrentValue(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "metadata absent guard issue")

	clitest.RunCLI(t, env, dir, "meta", "set", "--if-absent", ref, "deck.rank", "first")
	_, stderr, err := clitest.RunCLIWithErr(t, env, dir,
		"meta", "set", "--if-absent", ref, "deck.rank", "second")
	ce := clitest.RequireCLIError(t, err, cli.ExitConflict)
	assert.Equal(t, cli.KindConflict, ce.Kind)
	assert.Contains(t, stderr, "metadata_guard_failed")

	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{"deck.rank":"first"}`, string(issue.Issue.Metadata))
}

func TestMetaSetRejectsExplicitFalseIfAbsent(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "metadata false absent guard issue")

	_, stderr, err := clitest.RunCLIWithErr(t, env, dir,
		"meta", "set", "--if-absent=false", ref, "deck.rank", "first")
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Equal(t, cli.KindValidation, ce.Kind)
	assert.Contains(t, stderr, "--if-absent=false")

	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{}`, string(issue.Issue.Metadata))
}

func TestMetaSetIfValueRejectsStaleWriterAndAcceptsCurrentWriter(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "metadata value guard issue")

	clitest.RunCLI(t, env, dir, "meta", "set", ref, "deck.rank", "first")
	clitest.RunCLI(t, env, dir, "meta", "set", "--if-value", "first", ref, "deck.rank", "second")

	_, _, err := clitest.RunCLIWithErr(t, env, dir,
		"meta", "set", "--if-value", "first", ref, "deck.rank", "stale-write")
	_ = clitest.RequireCLIError(t, err, cli.ExitConflict)

	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{"deck.rank":"second"}`, string(issue.Issue.Metadata))
}

func TestMetaUnsetIfValueRejectsStaleWriterAndAcceptsCurrentWriter(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "metadata unset guard issue")

	clitest.RunCLI(t, env, dir, "meta", "set", ref, "deck.rank", "current")
	_, _, err := clitest.RunCLIWithErr(t, env, dir,
		"meta", "unset", "--if-value", "stale", ref, "deck.rank")
	_ = clitest.RequireCLIError(t, err, cli.ExitConflict)

	clitest.RunCLI(t, env, dir, "meta", "unset", "--if-value", "current", ref, "deck.rank")
	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{}`, string(issue.Issue.Metadata))
}

func TestMetaValueGuardSupportsRawJSON(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "metadata json guard issue")

	clitest.RunCLI(t, env, dir, "meta", "set", "--json-value", ref, "deck.rank", `1`)
	clitest.RunCLI(t, env, dir, "meta", "set", "--json-value", "--if-value", `1`, ref, "deck.rank", `2`)
	clitest.RunCLI(t, env, dir, "meta", "unset", "--json-value", "--if-value", `2`, ref, "deck.rank")

	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{}`, string(issue.Issue.Metadata))

	_, stderr, err := clitest.RunCLIWithErr(t, env, dir,
		"meta", "set", "--json-value", "--if-value", "null", ref, "deck.rank", "1")
	_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, stderr, "use --if-absent to match a missing key")

	_, stderr, err = clitest.RunCLIWithErr(t, env, dir,
		"meta", "unset", "--json-value", "--if-value", "null", ref, "deck.rank")
	_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, stderr, "skip the removal if the key was absent")
	assert.Contains(t, stderr, "pass the non-null value you observed")
	assert.NotContains(t, stderr, "--if-absent")
}

func TestMetaSetRejectsConflictingValueGuards(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "metadata conflicting guard issue")

	_, stderr, err := clitest.RunCLIWithErr(t, env, dir,
		"meta", "set", "--if-value", "current", "--if-absent", ref, "deck.rank", "next")
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Equal(t, cli.KindValidation, ce.Kind)
	assert.Contains(t, stderr, "mutually exclusive")
}

func TestMetaSetAndGetAgentOutput(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "agent metadata issue")

	setOut := clitest.RunCLI(t, env, dir, "--agent", "meta", "set", ref, "work.attention", "stuck")
	assert.Contains(t, setOut, "OK meta set")
	assert.Contains(t, setOut, "key=work.attention")
	assert.Contains(t, setOut, "revision=rev-2")

	getOut := clitest.RunCLI(t, env, dir, "--agent", "meta", "get", ref)
	assert.Contains(t, getOut, "OK meta get")
	assert.Contains(t, getOut, "key=work.attention")
	assert.Contains(t, getOut, `value="\"stuck\""`)
}

// TestMetaGetAgentQuotesValueWithSpaces: a metadata value containing spaces
// must be emitted as a single agent-quoted token so a whitespace-splitting
// parser cannot break the value= field apart. textsafe.Line alone leaves the
// space bare; agent quoting wraps the whole JSON value.
func TestMetaGetAgentQuotesValueWithSpaces(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "agent metadata spaces")

	clitest.RunCLI(t, env, dir, "meta", "set", ref, "work.note", "hello world")

	getOut := clitest.RunCLI(t, env, dir, "--agent", "meta", "get", ref)
	assert.Contains(t, getOut, "OK meta get")
	assert.Contains(t, getOut, "key=work.note")
	assert.Contains(t, getOut, `value="\"hello world\""`)
}

func TestMetaSetAndGetJSONOutput(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "json metadata issue")

	setOut := clitest.RunCLI(t, env, dir, "--json", "meta", "set", ref, "work.attention", "ok")
	var setPayload map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(setOut), &setPayload))
	assert.Contains(t, string(setPayload["issue"]), `"short_id":"`+ref+`"`)
	assert.Contains(t, string(setPayload["issue"]), `"revision":2`)

	getOut := clitest.RunCLI(t, env, dir, "--json", "meta", "get", ref)
	assert.JSONEq(t, fmt.Sprintf(
		`{"kata_api_version":1,"ref":%q,"revision":2,"metadata":{"work.attention":"ok"}}`,
		ref), getOut)
}

func TestMetaUnsetIfMatchStaleRevisionConflictsAndCorrectRevisionSucceeds(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "if match unset metadata issue")

	clitest.RunCLI(t, env, dir, "meta", "set", ref, "work.branch", "feature/example")

	_, stderr, err := clitest.RunCLIWithErr(t, env, dir, "meta", "unset", "--if-match", "rev-99", ref, "work.branch")
	ce := clitest.RequireCLIError(t, err, cli.ExitConfirm)
	assert.Equal(t, cli.KindConfirm, ce.Kind)
	assert.Contains(t, stderr, "revision conflict")

	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{"work.branch":"feature/example"}`, string(issue.Issue.Metadata))

	out := clitest.RunCLI(t, env, dir, "meta", "unset", "--if-match", "2", ref, "work.branch")
	assert.Contains(t, out, "unset")
	assert.Contains(t, out, "work.branch")
	assert.Contains(t, out, "rev-3")

	issue = fetchMetaIssueViaHTTP(t, env, pid, ref)
	assert.JSONEq(t, `{}`, string(issue.Issue.Metadata))
}

type metaIssueResponse struct {
	Issue struct {
		ShortID  string         `json:"short_id"`
		Metadata jsontext.Value `json:"metadata"`
		Revision int64          `json:"revision"`
	} `json:"issue"`
}

func fetchMetaIssueViaHTTP(t *testing.T, env *testenv.Env, pid int64, ref string) metaIssueResponse {
	t.Helper()
	issue := clitest.GetJSON[metaIssueResponse](t, env.URL+"/api/v1/projects/"+clitest.Itoa(pid)+"/issues/"+ref)
	if len(strings.TrimSpace(string(issue.Issue.Metadata))) == 0 {
		issue.Issue.Metadata = jsontext.Value(`{}`)
	}
	return issue
}
