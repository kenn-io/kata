package issuecmd

import (
	"encoding/json"
	"encoding/json/jsontext"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestMetaGetUsesMetadataEndpoint(t *testing.T) {
	var metadataCalls atomic.Int64
	var showCalls atomic.Int64
	server := clitest.NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	ref := realdaemon.CreateIssue(t, env, pid, "metadata string issue")

	out := realdaemon.RunCLI(t, env, dir, "meta", "set", ref, "work.attention", "needs-human")
	assert.Contains(t, out, "set")
	assert.Contains(t, out, ref)
	assert.Contains(t, out, "work.attention")
	assert.Contains(t, out, "rev-2")

	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{"work.attention":"needs-human"}`, string(issue.Issue.Metadata))

	getOut := realdaemon.RunCLI(t, env, dir, "meta", "get", ref, "work.attention")
	assert.Equal(t, "needs-human", getOut)
}

// respondMetaPatch answers a metadata write with the issue at revision 2.
func respondMetaPatch(d *clitest.FakeDaemon) {
	var patched api.PatchIssueMetadataResponse
	patched.Body.Issue = fakeStoredIssue("abc4", "metadata issue", func(i *db.Issue) { i.Revision, i.Metadata = 2, `{"work.attention":"ok"}` })
	patched.Body.Changed = true
	d.Respond("POST "+fakeIssuePathIn(fakeProjectID, "abc4")+"/metadata", patched)
}

func TestMetaPatchRequest(t *testing.T) {
	for _, tc := range []struct {
		name, ifMatch string
		args          []string
		body          string // without the actor
	}{
		{"string", "", []string{"set", "abc4", "work.attention", "ok"}, `{"patch":{"work.attention":"ok"}}`},
		{"JSON", "", []string{"set", "--json-value", "abc4", "work.state", `{"attention":"ok","count":2}`}, `{"patch":{"work.state":{"attention":"ok","count":2}}}`},
		{"unset", "", []string{"unset", "abc4", "work.branch"}, `{"patch":{"work.branch":null}}`},
		{"set at a revision", `"rev-1"`, []string{"set", "--if-match", "1", "abc4", "work.attention", "ok"}, `{"patch":{"work.attention":"ok"}}`},
		{"set at a named revision", `"rev-99"`, []string{"set", "--if-match", "rev-99", "abc4", "work.attention", "ok"}, `{"patch":{"work.attention":"ok"}}`},
		{"unset at a revision", `"rev-2"`, []string{"unset", "--if-match", "2", "abc4", "work.branch"}, `{"patch":{"work.branch":null}}`},
		{"set if absent", "", []string{"set", "--if-absent", "abc4", "deck.rank", "first"}, `{"patch":{"deck.rank":"first"},"guard":{"key":"deck.rank","if_absent":true}}`},
		{"set if value", "", []string{"set", "--if-value", "first", "abc4", "deck.rank", "second"}, `{"patch":{"deck.rank":"second"},"guard":{"key":"deck.rank","if_value":"\"first\""}}`},
		{"unset if value", "", []string{"unset", "--if-value", "current", "abc4", "deck.rank"}, `{"patch":{"deck.rank":null},"guard":{"key":"deck.rank","if_value":"\"current\""}}`},
		{"set if JSON value", "", []string{"set", "--json-value", "--if-value", "1", "abc4", "deck.rank", "2"}, `{"patch":{"deck.rank":2},"guard":{"key":"deck.rank","if_value":"1"}}`},
		{"unset if JSON value", "", []string{"unset", "--json-value", "--if-value", "2", "abc4", "deck.rank"}, `{"patch":{"deck.rank":null},"guard":{"key":"deck.rank","if_value":"2"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			respondMetaPatch(d)
			d.Output(append([]string{"--as", "worker", "meta"}, tc.args...)...)
			sent := d.Request("POST", fakeIssuePathIn(fakeProjectID, "abc4")+"/metadata")
			assert.JSONEq(t, strings.Replace(tc.body, "{", `{"actor":"worker",`, 1), string(sent.Body))
			assert.Equal(t, tc.ifMatch, sent.Header.Get("If-Match"))
		})
	}
}

func TestMetaPatchOutput(t *testing.T) {
	d := newBoundFakeDaemon(t)
	respondMetaPatch(d)
	assert.Equal(t, "meta set abc4 work.attention rev-2\n", d.Output("meta", "set", "abc4", "work.attention", "ok"))
	assert.Equal(t, "meta unset abc4 work.branch rev-2\n", d.Output("meta", "unset", "abc4", "work.branch"))
	assert.Equal(t, "OK meta set abc4 key=work.attention revision=rev-2 changed=true\n- ref=abc4 key=work.attention revision=rev-2 changed=true\n",
		d.Output("--agent", "meta", "set", "abc4", "work.attention", "ok"))
	var got struct {
		KataAPIVersion int `json:"kata_api_version"`
		Changed        bool
		Issue          struct {
			ShortID  string `json:"short_id"`
			Revision int64
		}
	}
	require.NoError(t, json.Unmarshal([]byte(d.Output("--json", "meta", "set", "abc4", "work.attention", "ok")), &got))
	assert.Equal(t, 1, got.KataAPIVersion)
	assert.True(t, got.Changed)
	assert.Equal(t, "abc4", got.Issue.ShortID)
	assert.Equal(t, int64(2), got.Issue.Revision)
}

func TestMetaPatchReportsARefusal(t *testing.T) {
	for _, tc := range []struct {
		status        int
		code, message string
		kind          cli.ErrKind
		exit          int
		want          string
	}{
		{http.StatusBadRequest, "invalid_metadata_value", "must be one of: ok, needs-human, stuck", cli.KindValidation, cli.ExitValidation, "invalid_metadata_value: must be one of: ok, needs-human, stuck"},
		{http.StatusPreconditionFailed, "revision_conflict", "current revision is 1", cli.KindConfirm, cli.ExitConfirm, "revision_conflict: revision conflict: current revision is 1"},
		{http.StatusConflict, "metadata_guard_failed", "the value changed", cli.KindConflict, cli.ExitConflict, "metadata_guard_failed: the value changed"},
	} {
		for _, args := range [][]string{{"meta", "set", "abc4", "work.attention", "working"}, {"meta", "unset", "abc4", "work.attention"}} {
			t.Run(tc.code+" "+args[1], func(t *testing.T) {
				d := newBoundFakeDaemon(t)
				d.RespondStatus("POST "+fakeIssuePathIn(fakeProjectID, "abc4")+"/metadata", tc.status, fakeError(tc.status, tc.code, tc.message))
				out, _, err := d.Run(args...)
				assert.Empty(t, out)
				ce := clitest.RequireCLIError(t, err, tc.exit)
				assert.Equal(t, tc.kind, ce.Kind)
				assert.Equal(t, tc.want, ce.Message)
			})
		}
	}
}

func TestMetaRejectsBadArgumentsBeforeAnyRequest(t *testing.T) {
	const useUnset = "null is not allowed with --json-value; use `kata meta unset` to clear a key"
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"broken JSON", []string{"set", "--json-value", "abc4", "work.state", `{"broken"`}, "invalid JSON"},
		{"null", []string{"set", "--json-value", "abc4", "work.state", "null"}, useUnset},
		{"null attention", []string{"set", "--json-value", "abc4", "work.attention", "null"}, "ok, needs-human, stuck; " + useUnset},
		{"null PR state", []string{"set", "--json-value", "abc4", "work.pr_state", "null"}, "open, merged, closed; " + useUnset},
		{"empty revision", []string{"set", "--if-match", "", "abc4", "work.attention", "ok"}, "--if-match"},
		{"blank revision", []string{"set", "--if-match", "   ", "abc4", "work.attention", "ok"}, "--if-match"},
		{"empty unset revision", []string{"unset", "--if-match", "", "abc4", "work.branch"}, "--if-match"},
		{"false guard", []string{"set", "--if-absent=false", "abc4", "deck.rank", "first"}, "--if-absent=false is not allowed"},
		{"two guards", []string{"set", "--if-value", "current", "--if-absent", "abc4", "deck.rank", "next"}, "--if-value and --if-absent are mutually exclusive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := clitest.NewFakeDaemon(t).Run(append([]string{"meta"}, tc.args...)...)
			ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
			assert.Equal(t, cli.KindValidation, ce.Kind)
			assert.Contains(t, ce.Message, tc.want)
		})
	}
}

func TestMetaGetOutput(t *testing.T) {
	const stored = `{"work.attention":"stuck","work.note":"hello world","work.state":{"attention":"ok","count":2}}`
	for _, tc := range []struct {
		name, metadata string
		args           []string
		want           string
	}{
		{"all", stored, nil, "work.attention = \"stuck\"\nwork.note = \"hello world\"\nwork.state = {\"attention\":\"ok\",\"count\":2}\n"},
		// A value with spaces must stay one token for a parser that splits at spaces.
		{"all for agents", stored, []string{"--agent"}, "OK meta get abc4 count=3 revision=rev-1\n" +
			`- key=work.attention value="\"stuck\""` + "\n" +
			`- key=work.note value="\"hello world\""` + "\n" +
			`- key=work.state value="{\"attention\":\"ok\",\"count\":2}"` + "\n"},
		{"all as JSON", stored, []string{"--json"}, `{"kata_api_version":1,"ref":"abc4","revision":1,"metadata":` + stored + `}`},
		{"none", `{}`, nil, "no metadata\n"},
		{"key as JSON", stored, []string{"work.state", "--json"}, `{"kata_api_version":1,"ref":"abc4","revision":1,"key":"work.state","value":{"attention":"ok","count":2}}`},
		{"missing key", `{}`, []string{"work.missing"}, ""},
		{"missing key for agents", `{}`, []string{"work.missing", "--agent"}, "OK meta get abc4 count=0 revision=rev-1\n"},
		{"missing key as JSON", `{}`, []string{"work.missing", "--json"}, `{"kata_api_version":1,"ref":"abc4","revision":1,"key":"work.missing","value":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			var read api.GetIssueMetadataResponse
			read.Body.Issue = api.IssueMetadataOut{ShortID: "abc4", Metadata: api.JSONRawObject(tc.metadata), Revision: 1}
			d.Respond("GET "+fakeIssuePathIn(fakeProjectID, "abc4")+"/metadata", read)
			out := d.Output(append([]string{"meta", "get", "abc4"}, tc.args...)...)
			if strings.HasPrefix(tc.want, "{") {
				assert.JSONEq(t, tc.want, out)
			} else {
				assert.Equal(t, tc.want, out)
			}
		})
	}
}

func TestMetaGetReportsAMissingIssue(t *testing.T) {
	d := newBoundFakeDaemon(t)
	d.RespondStatus("GET "+fakeIssuePathIn(fakeProjectID, "zzzz")+"/metadata", http.StatusNotFound, fakeError(http.StatusNotFound, "issue_not_found", "issue not found"))
	_, _, err := d.Run("meta", "get", "zzzz", "work.missing")
	assert.Equal(t, cli.KindNotFound, clitest.RequireCLIError(t, err, cli.ExitNotFound).Kind)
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
