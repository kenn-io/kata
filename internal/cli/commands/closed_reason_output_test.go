package commands

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/charmbracelet/colorprofile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/db"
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
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	old := clitest.CreateIssue(t, env, pid, "zebrafish ledger")
	replacement := clitest.CreateIssue(t, env, pid, "replacement plan")
	clitest.RunCLI(t, env, dir, "close", old, "--superseded-by", replacement,
		"--message", "Replaced by the newer plan, nothing left here.")

	assert.Contains(t, clitest.RunCLI(t, env, dir, "show", old), "[closed · superseded by "+replacement+"]")
	assert.Contains(t, clitest.RunCLI(t, env, dir, "show", old, "--agent"), "Successor: "+replacement)
	assert.Contains(t, clitest.RunCLI(t, env, dir, "search", "zebrafish"), "closed · superseded by "+replacement+"  ")
	list := clitest.RunCLI(t, env, dir, "list", "--status", "closed")
	assert.Contains(t, list, "· superseded by "+replacement)
	assert.Contains(t, clitest.RunCLI(t, env, dir, "list", "--status", "closed", "--agent"), "successor="+replacement)
}

func TestSearchBareSuccessorInSearchedProject(t *testing.T) {
	const closed = `{"issue":{"short_id":"abc2","title":"closed one","status":"closed","closed_reason":"duplicate"},` +
		`"successor":{"short_id":"abcd","qualified_id":"agenda#abcd"},"score":1,"matched_in":["title"]}`
	body := `{"query":"one","mode":"lexical","results":[` + closed + `]}`
	assert.Contains(t, renderSearchIn(t, cli.OutputHuman, body, "agenda"), "closed · duplicate of abcd  ")
	assert.Contains(t, renderSearchIn(t, cli.OutputHuman, body, "other"), "closed · duplicate of agenda#abcd  ")
	assert.Contains(t, renderSearchIn(t, cli.OutputAgent, body, "agenda"), "successor=abcd")
}

func TestClosedSuccessorFormsEndToEnd(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	other, err := env.DB.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)

	dup := clitest.CreateIssue(t, env, pid, "quokka duplicate")
	canonical := clitest.CreateIssue(t, env, pid, "quokka canonical")
	clitest.RunCLI(t, env, dir, "close", dup, "--duplicate-of", canonical,
		"--message", "Same report as the canonical issue.")
	assert.Contains(t, clitest.RunCLI(t, env, dir, "show", dup), "[closed · duplicate of "+canonical+"]")

	old := clitest.CreateIssue(t, env, pid, "wombat plan")
	foreign := clitest.CreateIssue(t, env, pid, "wombat replacement")
	clitest.RunCLI(t, env, dir, "close", old, "--superseded-by", foreign,
		"--message", "Replaced by the plan tracked elsewhere.")
	moved, err := env.DB.IssueByShortID(t.Context(), pid, foreign, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, err = env.DB.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
		IssueID: moved.ID, FromProjectID: pid, ToProjectID: other.ID,
		IfMatchRev: moved.Revision, Actor: "tester",
	})
	require.NoError(t, err)
	assert.Contains(t, clitest.RunCLI(t, env, dir, "show", old), "[closed · superseded by other-project#"+foreign+"]")
	assert.Contains(t, clitest.RunCLI(t, env, dir, "search", "wombat", "--agent"),
		"reason=superseded successor=other-project#"+foreign)
	assert.Contains(t, clitest.RunCLI(t, env, dir, "search", "quokka", "--agent"),
		"reason=duplicate successor="+canonical)

	all, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), env.URL), "list", "--all", "--status", "closed")
	require.NoError(t, err)
	assert.Contains(t, all, "· duplicate of kata#"+canonical)
	assert.Contains(t, all, "· superseded by other-project#"+foreign)
	allAgent, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), env.URL), "list", "--all", "--status", "closed", "--agent")
	require.NoError(t, err)
	assert.Contains(t, allAgent, "successor=other-project#"+foreign)
}

func TestCloseWithCrossProjectSuccessor(t *testing.T) {
	env, dir, projectID := clitest.SetupCLIWorkspace(t)
	other, err := env.DB.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	replacement, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: other.ID, Title: "Canonical plan", Author: "tester",
	})
	require.NoError(t, err)
	qualified := other.Name + "#" + replacement.ShortID

	for _, tc := range []struct {
		flag, ref, status string
	}{
		{"--superseded-by", qualified, "superseded by"},
		{"--duplicate-of", replacement.UID, "duplicate of"},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			issue := clitest.CreateIssue(t, env, projectID, "Old plan "+tc.flag)
			clitest.RunCLI(t, env, dir, "close", issue, tc.flag, tc.ref,
				"--message", "Continued in the canonical plan in the other project.")
			assert.Contains(t, clitest.RunCLI(t, env, dir, "show", issue),
				"[closed · "+tc.status+" "+qualified+"]")
		})
	}
}
