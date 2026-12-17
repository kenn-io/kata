package main

import (
	"encoding/json"
	"encoding/json/jsontext"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func createNextTestIssue(t *testing.T, env *testenv.Env, projectID int64, title string, priority *int64) string {
	t.Helper()
	payload := map[string]any{"actor": "tester", "title": title}
	if priority != nil {
		payload["priority"] = *priority
	}
	type response struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}
	created := postJSON[response](t, env.URL+"/api/v1/projects/"+itoa(projectID)+"/issues", payload)
	return created.Issue.ShortID
}

func createFullNextTestIssue(t *testing.T, env *testenv.Env, dir, title string) string {
	t.Helper()
	ref := trimLine(runCLI(t, env, dir, "--as", "tester", "--quiet", "create", title,
		"--body", "Detailed issue context.",
		"--priority", "1",
		"--label", "bug",
		"--label", "ready",
		"--meta", "work.mode=full"))
	runCLI(t, env, dir, "--as", "tester", "comment", ref, "--body", "Detailed comment record.")
	return ref
}

func TestNext_HumanSelectsP0AndPrintsOneReadyRow(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	p0 := int64(0)
	highest := createNextTestIssue(t, env, pid, "highest priority", &p0)
	createNextTestIssue(t, env, pid, "newer unprioritized", nil)

	out := runCLI(t, env, dir, "next")

	assert.Len(t, strings.Split(out, "\n"), 1, "next prints exactly one row")
	assert.Contains(t, out, highest)
	assert.Contains(t, out, "• P0")
	assert.Contains(t, out, "highest priority")
	assert.NotContains(t, out, "newer unprioritized")
	assert.NotContains(t, out, "Ready:")
}

func TestNext_SkipsParkedMetadata(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	actionable := createIssue(t, env, pid, "actionable candidate")
	someday := createIssue(t, env, pid, "someday parked")
	future := createIssue(t, env, pid, "future parked")
	runCLI(t, env, dir, "meta", "set", "--json-value", someday, "someday", "true")
	runCLI(t, env, dir, "meta", "set", future, "scheduled_on", "2100-01-01")

	out := runCLI(t, env, dir, "next")
	assert.Contains(t, out, actionable)
	assert.NotContains(t, out, someday)
	assert.NotContains(t, out, future)
}

func TestNext_AgentOutputIsOneLine(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	p0 := int64(0)
	ref := createNextTestIssue(t, env, pid, "highest priority", &p0)

	out := runCLI(t, env, dir, "--agent", "next")

	assert.Equal(t, `OK next issue=`+ref+` priority=0 title="highest priority"`, out)
	assert.NotContains(t, out, "owner=")
}

func TestNext_JSONWrapsSelectedRawIssue(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createNextTestIssue(t, env, pid, "json candidate", nil)

	out := runCLI(t, env, dir, "--json", "next")
	var got map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Contains(t, got, "issue")
	assert.NotContains(t, got, "issues")
	var issue map[string]any
	require.NoError(t, json.Unmarshal(got["issue"], &issue))
	assert.Equal(t, ref, issue["short_id"])
	assert.Equal(t, "json candidate", issue["title"])
}

func TestNext_EmptyOutputs(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "human", args: []string{"next"}, want: "No ready issues."},
		{name: "agent", args: []string{"--agent", "next"}, want: "OK next found=false"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, dir, _ := setupCLIWorkspace(t)
			assert.Equal(t, tt.want, runCLI(t, env, dir, tt.args...))
		})
	}

	t.Run("json", func(t *testing.T) {
		env, dir, _ := setupCLIWorkspace(t)
		out := runCLI(t, env, dir, "--json", "next")
		var got map[string]jsontext.Value
		require.NoError(t, json.Unmarshal([]byte(out), &got))
		assert.Equal(t, "null", string(got["issue"]))
		assert.NotContains(t, got, "issues")
	})
}

func TestNext_HumanFullUsesShowDetail(t *testing.T) {
	env, dir, _ := setupCLIWorkspace(t)
	ref := createFullNextTestIssue(t, env, dir, "full detail candidate")

	out := runCLI(t, env, dir, "next", "--full")

	assert.Contains(t, out, ref+"  full detail candidate  [open]  by tester")
	assert.Contains(t, out, "Detailed issue context.")
	assert.Contains(t, out, "--- comments ---")
	assert.Contains(t, out, "Detailed comment record.")
	assert.Contains(t, out, "--- labels ---")
	assert.Contains(t, out, "bug, ready")
	assert.Contains(t, out, "--- metadata ---")
	assert.Contains(t, out, `work.mode = "full"`)
	assert.NotContains(t, out, "• P1")
}

func TestNext_AgentFullUsesNextHeaderAndShowSections(t *testing.T) {
	t.Setenv("KATA_TEAMMATE", "")
	env, dir, _ := setupCLIWorkspace(t)
	ref := createFullNextTestIssue(t, env, dir, "agent full candidate")

	out := runCLI(t, env, dir, "--agent", "next", "--full")

	assert.True(t, strings.HasPrefix(out, "OK next "+ref+"\n"), out)
	assert.Contains(t, out, "Issue: "+ref+` "agent full candidate"`)
	assert.Contains(t, out, "Status: open\n")
	assert.Contains(t, out, "Labels: bug,ready\n")
	assert.Contains(t, out, "Priority: 1\n")
	assert.Contains(t, out, "Body:\n```text\nDetailed issue context.\n```\n")
	assert.Contains(t, out, "Comments:\n")
	assert.Regexp(t, regexp.MustCompile(`(?m)^- uid=[0-9A-HJKMNP-TV-Z]{26} author=tester handle=c:[0-9a-hjkmnp-tv-z]{6,26} issue_uid=[0-9A-HJKMNP-TV-Z]{26} issue_short_id=[0-9a-z]{4,26} attributed_teammate="" creation="attribution=legacy source=tester" created_at=[^ \n]+ author_filter=tester$`), out)
	assert.Contains(t, out, "Detailed comment record.")
}

func TestNext_JSONFullUsesShowEnvelope(t *testing.T) {
	env, dir, _ := setupCLIWorkspace(t)
	ref := createFullNextTestIssue(t, env, dir, "json full candidate")

	out := runCLI(t, env, dir, "--json", "next", "--full")
	var got map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(out), &got))

	for _, key := range []string{"issue", "comments", "labels", "links"} {
		assert.Contains(t, got, key)
	}
	assert.NotContains(t, got, "issues")
	var issue map[string]any
	require.NoError(t, json.Unmarshal(got["issue"], &issue))
	assert.Equal(t, ref, issue["short_id"])
	assert.Equal(t, "json full candidate", issue["title"])
}

func TestNext_AllFullResolvesQualifiedProject(t *testing.T) {
	env, _, pid := setupCLIWorkspace(t)
	peer := createIssue(t, env, pid, "local peer")
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	target := createNextTestIssue(t, env, project.ID, "global full candidate", new(int64(0)))
	postJSONOK(t, env.URL+"/api/v1/projects/"+itoa(project.ID)+"/issues/"+target+"/links",
		map[string]any{"actor": "tester", "type": "related", "to_ref": "kata#" + peer})

	out := requireCmdOutput(t, env, "next", "--all", "--full")

	assert.Contains(t, out, target+"  global full candidate  [open]  by tester")
	assert.Contains(t, out, "related: kata#"+peer)
}

func TestNext_EmptyFullMatchesCompactOutputs(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "human", args: []string{"next"}},
		{name: "agent", args: []string{"--agent", "next"}},
		{name: "json", args: []string{"--json", "next"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, dir, _ := setupCLIWorkspace(t)
			compact := runCLI(t, env, dir, tt.args...)
			fullArgs := append(append([]string(nil), tt.args...), "--full")
			assert.Equal(t, compact, runCLI(t, env, dir, fullArgs...))
		})
	}
}

func TestNext_OwnershipAndLabelFiltersMirrorReady(t *testing.T) {
	t.Run("ownership", func(t *testing.T) {
		env, dir, pid := setupCLIWorkspace(t)
		unowned := createIssue(t, env, pid, "unowned candidate")
		owned := createIssue(t, env, pid, "owned candidate")
		runCLI(t, env, dir, "assign", owned, "alice")

		assert.Contains(t, runCLI(t, env, dir, "next", "--unowned"), unowned)
		assert.Contains(t, runCLI(t, env, dir, "next", "--owner", "alice"), owned)
	})

	t.Run("labels", func(t *testing.T) {
		env, dir, pid := setupCLIWorkspace(t)
		plain := createIssue(t, env, pid, "plain candidate")
		bug := createIssue(t, env, pid, "bug candidate")
		runCLI(t, env, dir, "label", "add", bug, "bug")

		assert.Contains(t, runCLI(t, env, dir, "next", "--label", "bug"), bug)
		assert.Contains(t, runCLI(t, env, dir, "next", "--no-label", "bug"), plain)
	})
}

func TestNext_AllQualifiesRefAndPreservesProjectNameInJSON(t *testing.T) {
	env, _, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "global candidate")

	agentOut := requireCmdOutput(t, env, "--agent", "next", "--all")
	assert.Contains(t, agentOut, "issue=kata#"+ref)

	jsonOut := requireCmdOutput(t, env, "--json", "next", "--all")
	var got struct {
		Issue map[string]any `json:"issue"`
	}
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &got))
	assert.Equal(t, "kata", got.Issue["project_name"])
}

func TestNext_AllValidationMirrorsReady(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "project", args: []string{"--project", "anything", "next", "--all"}, want: "mutually exclusive"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, dir, _ := setupCLIWorkspace(t)
			_, err := runCLICapture(t, env, dir, tt.args...)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestNext_AllAcceptsFilterFlags(t *testing.T) {
	// next shares ready's option validation: the scoped filters compose with
	// --all so an agent can pick, e.g., the next unowned issue anywhere.
	env, _, pid := setupCLIWorkspace(t)
	createIssue(t, env, pid, "alpha")

	out, err := runCmdOutput(t, env, "next", "--all", "--unowned")
	require.NoError(t, err)
	assert.Contains(t, out, "alpha")
}

func TestNext_UnownedAndOwnerAreMutuallyExclusive(t *testing.T) {
	env, dir, _ := setupCLIWorkspace(t)
	_, err := runCLICapture(t, env, dir, "next", "--unowned", "--owner", "alice")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mutually exclusive")
}

func TestNext_HasNoLimitFlag(t *testing.T) {
	env, dir, _ := setupCLIWorkspace(t)
	_, err := runCLICapture(t, env, dir, "next", "--limit", "1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown flag: --limit")
}

func TestNextClaim(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	createNextTestIssue(t, env, pid, "other queue", new(int64(0)))
	skipped := createNextTestIssue(t, env, pid, "excluded", new(int64(0)))
	runCLI(t, env, dir, "label", "add", skipped, "bug")
	runCLI(t, env, dir, "label", "add", skipped, "held")
	ref := createFullNextTestIssue(t, env, dir, "first task")
	args := []string{"next", "--claim", "--unowned", "--as", "alice", "--label", "bug", "--no-label", "held", "--ttl", "1m", "--idempotency-key", "job-1"}
	out := runCLI(t, env, dir, append(args, "--json")...)
	var got map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Len(t, got, 4)
	assert.Equal(t, "true", string(got["held"]))
	assert.Equal(t, "true", string(got["changed"]))
	assert.Contains(t, got, "kata_api_version")
	var issue map[string]any
	require.NoError(t, json.Unmarshal(got["issue"], &issue))
	require.Equal(t, ref, issue["short_id"])
	assert.Equal(t, "alice", issue["owner"])
	assert.Equal(t, "Detailed issue context.", issue["body"])
	expiry, ok := issue["assignment_expires_on"].(string)
	require.True(t, ok)
	require.NotEmpty(t, expiry)
	assert.Equal(t, "OK next issue="+ref+" priority=1 owner=alice"+` title="first task"`,
		runCLI(t, env, dir, "next", "--owner", "alice", "--agent"))
	var preview struct {
		Issue readyIssueForCLI `json:"issue"`
	}
	require.NoError(t, json.Unmarshal([]byte(runCLI(t, env, dir, "next", "--owner", "alice", "--json")), &preview))
	assert.Equal(t, &expiry, preview.Issue.AssignmentExpiresOn)
	assert.Equal(t, "OK next issue="+ref+" priority=1 owner=alice assignment-expires-on="+expiry+` changed=false held=true title="first task"`,
		runCLI(t, env, dir, append(args, "--agent")...))
	assert.Contains(t, runCLI(t, env, dir, args...), "first task (alice until "+expiry+")")
	assert.Empty(t, runCLI(t, env, dir, append(args, "--quiet")...))

	selected, err := env.DB.IssueByShortID(t.Context(), pid, ref, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, _, _, err = env.DB.CloseIssue(t.Context(), selected.ID, "done", "alice", "", nil)
	require.NoError(t, err)
	out, err = runCLICapture(t, env, dir, append(args, "--json")...)
	var conflict *cliError
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, ExitConflict, conflict.ExitCode)
	require.Equal(t, kindConflict, conflict.Kind)
	require.ErrorContains(t, err, ref)
	require.ErrorContains(t, err, "closed")
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Equal(t, "false", string(got["held"]))
	require.Equal(t, "false", string(got["changed"]))
}

func TestNextClaimHumanExpiry(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createNextTestIssue(t, env, pid, "task", nil)
	args := []string{"next", "--claim", "--as", "alice", "--ttl", "1h", "--idempotency-key", "job"}
	for _, renew := range []bool{false, true} {
		if renew {
			runCLI(t, env, dir, "claim", ref, "--as", "alice", "--ttl", "2h")
		}
		out := runCLI(t, env, dir, args...)
		issue, err := env.DB.IssueByShortID(t.Context(), pid, ref, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.NotNil(t, issue.AssignmentExpiresOn)
		assert.Contains(t, out, "until "+issue.AssignmentExpiresOn.UTC().Format(time.RFC3339Nano))
		assert.NotContains(t, runCLI(t, env, dir, "next", "--owner", "alice"), "until")
	}
}

func TestNextClaimEmpty(t *testing.T) {
	env, dir, _ := setupCLIWorkspace(t)
	assert.Equal(t, "No ready issues.", runCLI(t, env, dir, "next", "--claim", "--ttl", "1m"))
	assert.Equal(t, "OK next found=false changed=false held=false", runCLI(t, env, dir, "next", "--claim", "--ttl", "1m", "--agent"))
	assert.JSONEq(t, `{"kata_api_version":1,"issue":null,"changed":false,"held":false}`, runCLI(t, env, dir, "next", "--claim", "--ttl", "1m", "--json"))
}

func TestNextClaimSavedEmptyResult(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	args := []string{"next", "--claim", "--ttl", "1m", "--idempotency-key", "poll-1"}
	const saved = "The saved result for this request is empty. Use a new --idempotency-key for a fresh selection."
	assert.Equal(t, saved, runCLI(t, env, dir, args...))

	ref := createNextTestIssue(t, env, pid, "new work", nil)
	assert.Equal(t, saved, runCLI(t, env, dir, args...))
	assert.Empty(t, runCLI(t, env, dir, append(args, "--quiet")...))
	assert.Equal(t, "OK next found=false changed=false held=false", runCLI(t, env, dir, append(args, "--agent")...))
	assert.JSONEq(t, `{"kata_api_version":1,"issue":null,"changed":false,"held":false}`, runCLI(t, env, dir, append(args, "--json")...))
	assert.Contains(t, runCLI(t, env, dir, "next", "--claim", "--ttl", "1m", "--idempotency-key", "poll-2"), ref)
}

func TestNextClaimTTLValidation(t *testing.T) {
	for _, args := range [][]string{{"next", "--claim"}, {"next", "--claim", "--ttl", "30s"}, {"claim", "abc4", "--ttl", "30s"}} {
		_, _, err := executeRootCapture(t, contextWithBaseURL(t.Context(), "http://127.0.0.1:1"), args...)
		var validation *cliError
		require.ErrorAs(t, err, &validation)
		require.Equal(t, kindValidation, validation.Kind)
		require.Equal(t, ExitValidation, validation.ExitCode)
	}
}

func TestNextClaimFlags(t *testing.T) {
	env, dir, _ := setupCLIWorkspace(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--claim", "--all"}, "none of the others"},
		{[]string{"--claim", "--owner", "alice"}, "none of the others"},
		{[]string{"--claim", "--full"}, "none of the others"},
		{[]string{"--ttl", "0s"}, "--claim"},
		{[]string{"--idempotency-key", "key"}, "--claim"},
		{[]string{"--claim", "--idempotency-key", "  "}, "must not be blank"},
		{[]string{"--claim", "--ttl", "60.5s"}, "whole number"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			_, err := runCLICapture(t, env, dir, append([]string{"next"}, tc.args...)...)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestNextClaimSpokeRequiresFlags(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	project, err := env.DB.ProjectByID(t.Context(), pid)
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{
		ProjectID: pid, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example",
		HubProjectID: 42, HubProjectUID: project.UID, Actor: "tester", Enabled: true, PushEnabled: true,
	})
	require.NoError(t, err)
	for _, tc := range []struct{ flag, value, missing string }{
		{"--ttl", "5m", "--idempotency-key"},
		{"--idempotency-key", "run", "--ttl"},
	} {
		out, err := runCLICapture(t, env, dir, "next", "--claim", tc.flag, tc.value)
		require.Empty(t, out)
		require.ErrorContains(t, err, tc.missing)
		require.NotContains(t, err.Error(), tc.flag)
	}
}

func TestNextClaimInterruptedAssignment(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createNextTestIssue(t, env, pid, "first", nil)
	args := []string{"next", "--claim", "--as", "worker", "--ttl", "1h", "--agent", "--idempotency-key"}
	first := append(args, "first")
	require.Contains(t, runCLI(t, env, dir, first...), "held=true")
	runCLI(t, env, dir, "unassign", ref, "--as", "worker")
	require.Contains(t, runCLI(t, env, dir, append(args, "second")...), "held=true")
	out, err := runCLICapture(t, env, dir, first...)
	var conflict *cliError
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, ExitConflict, conflict.ExitCode)
	require.Contains(t, out, "changed=false held=false")
}

func TestNextClaimHelpWarnsAboutLostReplies(t *testing.T) {
	help := newNextCmd().Flags().Lookup("claim").Usage
	require.Contains(t, help, "--idempotency-key")
	require.Contains(t, help, "second issue")
}
