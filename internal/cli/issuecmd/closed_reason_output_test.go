package issuecmd

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/charmbracelet/colorprofile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestClosedStatusLabel(t *testing.T) {
	reason := func(s string) *string { return &s }
	for name, tc := range map[string]struct {
		reason    *string
		successor string
		want      string
	}{
		"no reason":         {nil, "", "closed"},
		"empty reason":      {reason(""), "", "closed"},
		"plain reason":      {reason("done"), "", "closed · done"},
		"superseded":        {reason("superseded"), "abcd", "closed · superseded by abcd"},
		"duplicate":         {reason("duplicate"), "other#abcd", "closed · duplicate of other#abcd"},
		"successor ignored": {reason("done"), "abcd", "closed · done"},
		"reason sanitized":  {reason("wont\x1b[31mfix"), "", "closed · wontfix"},
		"missing successor": {reason("superseded"), "", "closed · superseded"},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, cli.ClosedStatusLabel(tc.reason, tc.successor))
		})
	}
}

func TestShowClosedStatusIncludesReasonAndSuccessor(t *testing.T) {
	show := func(t *testing.T, issue string) showResponseForCLI {
		t.Helper()
		var response showResponseForCLI
		require.NoError(t, json.Unmarshal([]byte(`{"issue":`+issue+`}`), &response))
		return response
	}
	const head = `"short_id":"x43q","uid":"01TEST","title":"agenda usage meter","author":"user-a","status":"closed",`
	t.Run("same project successor is bare", func(t *testing.T) {
		response := show(t, `{`+head+`"closed_reason":"superseded","successor":{"short_id":"abcd","qualified_id":"agenda#abcd"}}`)
		var out bytes.Buffer
		require.NoError(t, printShowHuman(&out, response, "agenda", nil, showView{}))
		assert.Contains(t, out.String(), "x43q  agenda usage meter  [closed · superseded by abcd]  by user-a\n")
		out.Reset()
		require.NoError(t, printShowAgent(&out, response, "agenda", "show", showView{}))
		assert.Contains(t, out.String(), "Reason: superseded")
		assert.Contains(t, out.String(), "Successor: abcd")
	})
	t.Run("cross project successor is qualified", func(t *testing.T) {
		response := show(t, `{`+head+`"closed_reason":"duplicate","successor":{"short_id":"abcd","qualified_id":"other#abcd"}}`)
		var out bytes.Buffer
		require.NoError(t, printShowHuman(&out, response, "agenda", nil, showView{}))
		assert.Contains(t, out.String(), "[closed · duplicate of other#abcd]")
	})
	t.Run("reason only", func(t *testing.T) {
		response := show(t, `{`+head+`"closed_reason":"done"}`)
		var out bytes.Buffer
		require.NoError(t, printShowHuman(&out, response, "agenda", nil, showView{}))
		assert.Contains(t, out.String(), "[closed · done]")
		out.Reset()
		require.NoError(t, printShowAgent(&out, response, "agenda", "show", showView{}))
		assert.NotContains(t, out.String(), "Successor")
	})
}

func TestSearchClosedRowsShowReasonAndAlignColumns(t *testing.T) {
	const open = `{"issue":{"short_id":"abc1","title":"open one","status":"open"},"score":1,"matched_in":["title"]}`
	const closed = `{"issue":{"short_id":"abc2","title":"closed one","status":"closed","closed_reason":"superseded"},` +
		`"successor":{"short_id":"abcd","qualified_id":"agenda#abcd"},"score":1,"matched_in":["title"]}`
	body := `{"query":"one","mode":"lexical","results":[` + open + `,` + closed + `]}`

	out := renderSearch(t, cli.OutputHuman, body)
	assert.Contains(t, out, "abc2      1.00  closed · superseded by agenda#abcd  closed one  (title)\n")
	assert.Contains(t, out, "abc1      1.00  open                                open one  (title)\n")

	agent := renderSearch(t, cli.OutputAgent, body)
	assert.Contains(t, agent, "reason=superseded")
	assert.Contains(t, agent, "successor=agenda#abcd")
}

func TestSearchAllOpenRowsKeepEightCellStatus(t *testing.T) {
	body := `{"query":"one","mode":"lexical","results":[{"issue":{"short_id":"abc1","title":"open one","status":"open"},"score":1,"matched_in":["title"]}]}`
	assert.Equal(t, "abc1      1.00  open      open one  (title)\n", renderSearch(t, cli.OutputHuman, body))
}

func TestRenderRowShowsClosedLabelAfterTitle(t *testing.T) {
	r := cli.NewRowRendererFor(colorprofile.NoTTY)
	var buf bytes.Buffer
	require.NoError(t, r.RenderRows(&buf, []cli.IssueRow{{
		ID: "abc1", Title: "done deal", Owner: "carol", Status: "closed", ClosedLabel: "· wontfix",
	}}))
	assert.Equal(t, "✓ abc1        done deal (carol) · wontfix\n", buf.String())
}

func TestClosedRowLabelWithoutReasonIsEmpty(t *testing.T) {
	empty := ""
	assert.Empty(t, cli.ClosedRowLabel(nil, ""))
	assert.Empty(t, cli.ClosedRowLabel(&empty, "abcd"))
	done := "done"
	assert.Equal(t, "· done", cli.ClosedRowLabel(&done, ""))
}

func TestClosedReasonAndSuccessorReachShowSearchAndList(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	old := realdaemon.CreateIssue(t, env, pid, "zebrafish ledger")
	replacement := realdaemon.CreateIssue(t, env, pid, "replacement plan")
	realdaemon.RunCLI(t, env, dir, "close", old, "--superseded-by", replacement,
		"--message", "Replaced by the newer plan, nothing left here.")

	assert.Contains(t, realdaemon.RunCLI(t, env, dir, "show", old), "[closed · superseded by "+replacement+"]")
	assert.Contains(t, realdaemon.RunCLI(t, env, dir, "show", old, "--agent"), "Successor: "+replacement)
	assert.Contains(t, realdaemon.RunCLI(t, env, dir, "search", "zebrafish"), "closed · superseded by "+replacement+"  ")
	list := realdaemon.RunCLI(t, env, dir, "list", "--status", "closed")
	assert.Contains(t, list, "· superseded by "+replacement)
	assert.Contains(t, realdaemon.RunCLI(t, env, dir, "list", "--status", "closed", "--agent"), "successor="+replacement)
}

func TestSearchBareSuccessorInSearchedProject(t *testing.T) {
	const closed = `{"issue":{"short_id":"abc2","title":"closed one","status":"closed","closed_reason":"duplicate"},` +
		`"successor":{"short_id":"abcd","qualified_id":"agenda#abcd"},"score":1,"matched_in":["title"]}`
	body := `{"query":"one","mode":"lexical","results":[` + closed + `]}`
	assert.Contains(t, renderSearchIn(t, cli.OutputHuman, body, "agenda"), "closed · duplicate of abcd  ")
	assert.Contains(t, renderSearchIn(t, cli.OutputHuman, body, "other"), "closed · duplicate of agenda#abcd  ")
	assert.Contains(t, renderSearchIn(t, cli.OutputAgent, body, "agenda"), "successor=abcd")
}

// A successor in the issue's own project prints bare, any other one qualified.
// Reads across projects qualify both.
func TestClosedSuccessorForms(t *testing.T) {
	closed := func(ref, title, reason, successor string) api.IssueOut {
		_, short, _ := strings.Cut(successor, "#")
		return fakeIssue(ref, title, func(i *api.IssueOut) {
			i.Status, i.ClosedReason, i.Successor = "closed", &reason, &api.IssueRef{ShortID: short, QualifiedID: successor}
		})
	}
	local := closed("aaa1", "quokka duplicate", "duplicate", "example-project#ccc3")
	foreign := closed("bbb2", "wombat plan", "superseded", "other-project#ddd4")

	d := newBoundFakeDaemon(t)
	respondShow(d, fakeShow(local))
	respondShow(d, fakeShow(foreign))
	respondNoCloseEvidence(d)
	var list api.ListIssuesResponse
	var all api.ListAllIssuesResponse
	var search api.SearchResponse
	search.Body.Query, search.Body.Mode = "plan", "lexical"
	for _, issue := range []api.IssueOut{local, foreign} {
		list.Body.Issues = append(list.Body.Issues, issue)
		all.Body.Issues = append(all.Body.Issues, api.ListGlobalIssueOut{IssueOut: issue, ProjectName: fakeProjectName})
		search.Body.Results = append(search.Body.Results, api.SearchHit{Issue: issue.Issue, Successor: issue.Successor, Score: 1, MatchedIn: []string{"title"}})
	}
	list.Body.Complete, all.Body.Complete, search.Body.Complete = true, true, true
	d.Respond("GET "+fakeProjectPath+"/issues", list)
	d.Respond("GET /api/v1/issues", all)
	d.Respond("GET "+fakeProjectPath+"/search", search)

	for _, tc := range []struct {
		args           []string
		local, foreign string
	}{
		{[]string{"search", "plan"}, "closed · duplicate of ccc3  ", "closed · superseded by other-project#ddd4  "},
		{[]string{"search", "plan", "--agent"}, "reason=duplicate successor=ccc3", "reason=superseded successor=other-project#ddd4"},
		{[]string{"list", "--status", "closed"}, "(unowned) · duplicate of ccc3\n", "(unowned) · superseded by other-project#ddd4\n"},
		{[]string{"list", "--status", "closed", "--agent"}, "reason=duplicate successor=ccc3\n", "reason=superseded successor=other-project#ddd4\n"},
		{[]string{"list", "--status", "closed", "--all"}, "(unowned) · duplicate of example-project#ccc3\n", "(unowned) · superseded by other-project#ddd4\n"},
		{[]string{"list", "--status", "closed", "--all", "--agent"}, "reason=duplicate successor=example-project#ccc3\n", "reason=superseded successor=other-project#ddd4\n"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			out := d.Output(tc.args...)
			assert.Contains(t, out, tc.local)
			assert.Contains(t, out, tc.foreign)
		})
	}
	assert.Contains(t, d.Output("show", "aaa1"), "[closed · duplicate of ccc3]")
	assert.Contains(t, d.Output("show", "bbb2"), "[closed · superseded by other-project#ddd4]")
}

// The daemon resolves the successor, so the command sends each form unchanged.
func TestCloseSendsSuccessorRefUnchanged(t *testing.T) {
	for _, tc := range []struct{ flag, ref, reason string }{
		{"--superseded-by", "other-project#ddd4", "superseded"},
		{"--duplicate-of", "01HZNQ7VFPK1XGD8R5MABCDDD4", "duplicate"},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			d.Respond("POST "+fakeProjectPath+"/issues/aaa1/actions/close", fakeMutation(fakeIssue("aaa1", "Old plan", func(i *api.IssueOut) {
				i.Status, i.ClosedReason = "closed", &tc.reason
			})))
			assert.Contains(t, d.Output("close", "aaa1", tc.flag, tc.ref, "--message", "Continued in the canonical plan."), "aaa1 Old plan [closed]")
			var body api.CloseActionRequest
			d.Request("POST", fakeProjectPath+"/issues/aaa1/actions/close").Decode(t, &body.Body)
			assert.Equal(t, tc.reason, body.Body.Reason)
			assert.Equal(t, "Continued in the canonical plan.", body.Body.Message)
			require.Len(t, body.Body.Evidence, 1)
			assert.Equal(t, strings.TrimPrefix(tc.flag, "--"), string(body.Body.Evidence[0].Type))
			assert.Equal(t, tc.ref, body.Body.Evidence[0].IssueRef)
		})
	}
}
