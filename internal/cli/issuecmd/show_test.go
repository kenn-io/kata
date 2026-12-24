package issuecmd

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/textsafe"
)

type recordedMarkdownField struct {
	kind  cli.MarkdownFieldKind
	body  string
	width int
}

type recordingShowMarkdownRenderer struct {
	calls  []recordedMarkdownField
	failAt int
}

func (r *recordingShowMarkdownRenderer) Render(
	_ context.Context,
	kind cli.MarkdownFieldKind,
	body string,
	width int,
) (string, error) {
	r.calls = append(r.calls, recordedMarkdownField{kind: kind, body: body, width: width})
	if r.failAt > 0 && len(r.calls) == r.failAt {
		return "", errors.New("render failed")
	}
	return "\x1b[1m" + strings.TrimPrefix(body, "## ") + "\x1b[0m", nil
}

func createShowMarkdownFixture(t *testing.T, env *testenv.Env, dir string, projectID int64) string {
	t.Helper()
	type createResponse struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}
	created := clitest.PostJSON[createResponse](
		t,
		env.URL+"/api/v1/projects/"+clitest.Itoa(projectID)+"/issues",
		map[string]any{
			"actor": "user-a",
			"title": "rendered fields",
			"body":  "## Description",
		},
	)
	clitest.RunCLI(t, env, dir, "--as", "user-b", "comment", created.Issue.ShortID, "--body", "- comment item")
	return created.Issue.ShortID
}

func TestShowRenderRejectsStructuredModes(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "rendered issue")
	for _, mode := range []string{"--json", "--agent"} {
		t.Run(mode, func(t *testing.T) {
			_, err := clitest.RunCLICapture(t, env, dir, mode, "show", ref, "--render")
			cliErr := clitest.RequireCLIError(t, err, cli.ExitUsage)
			assert.Equal(t, cli.KindUsage, cliErr.Kind)
			assert.Contains(t, cliErr.Message, "--render requires human output")
		})
	}
}

func TestShowRenderNonTTYKeepsPlainOutputAndSkipsDisplayConfig(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := createShowMarkdownFixture(t, env, dir, pid)
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[display]
markdown_renderer = "not-an-array"
future_option = true
`), 0o600))

	plain := clitest.RunCLI(t, env, dir, "show", ref)
	rendered := clitest.RunCLI(t, env, dir, "show", ref, "--render")
	assert.Equal(t, plain, rendered)
	assert.Contains(t, rendered, "## Description")
}

func TestRenderShowFieldsScopesRendererToBodyAndComments(t *testing.T) {
	var response showResponseForCLI
	require.NoError(t, json.Unmarshal([]byte(`{
      "issue":{"short_id":"abc4","uid":"01TEST","title":"# literal title","body":"## Body","status":"open","author":"user-a","metadata":{"#key":"- value"}},
      "comments":[
        {"uid":"01COMMENT1","author":"user-b","body":"- comment"},
        {"uid":"01COMMENT2","author":"user-c","body":"## Second"},
        {"uid":"01COMMENT3","author":"user-d","body":""}
      ],
      "labels":[{"label":"- literal label"}]
    }`), &response))
	renderer := &recordingShowMarkdownRenderer{}

	_, err := renderShowFields(t.Context(), response, renderer, 80, showView{})
	require.NoError(t, err)
	require.Len(t, renderer.calls, 3)
	assert.Equal(t, cli.MarkdownDescription, renderer.calls[0].kind)
	assert.Equal(t, "## Body", renderer.calls[0].body)
	assert.Equal(t, cli.MarkdownComment, renderer.calls[1].kind)
	assert.Equal(t, "- comment", renderer.calls[1].body)
	assert.Equal(t, cli.MarkdownComment, renderer.calls[2].kind)
	assert.Equal(t, "## Second", renderer.calls[2].body)
	assert.Less(t, renderer.calls[1].width, 80)
	assert.Less(t, renderer.calls[2].width, 80)

	// Fields the view leaves out are never rendered, so a slow or failing
	// renderer on them cannot hold up or fail the read.
	for _, tc := range []struct {
		view  showView
		kinds []cli.MarkdownFieldKind
	}{
		{showView{comments: "index"}, []cli.MarkdownFieldKind{cli.MarkdownDescription}},
		{showView{comments: "none"}, []cli.MarkdownFieldKind{cli.MarkdownDescription}},
		{showView{oneComment: true}, []cli.MarkdownFieldKind{cli.MarkdownComment, cli.MarkdownComment}},
	} {
		renderer := &recordingShowMarkdownRenderer{}
		_, err := renderShowFields(t.Context(), response, renderer, 80, tc.view)
		require.NoError(t, err)
		var kinds []cli.MarkdownFieldKind
		for _, call := range renderer.calls {
			kinds = append(kinds, call.kind)
		}
		assert.Equal(t, tc.kinds, kinds, "view %+v", tc.view)
	}
}

func TestPrintShowHumanIndentsRenderedCommentWithANSIWidth(t *testing.T) {
	var response showResponseForCLI
	require.NoError(t, json.Unmarshal([]byte(`{
      "issue":{"short_id":"abc4","uid":"01TEST","title":"title","status":"open","author":"user-a"},
      "comments":[{"uid":"01COMMENT","author":"user-b","body":"source"}]
    }`), &response))
	fields := &renderedShowFields{
		comments: [][]string{{"\x1b[31mfirst\x1b[0m", "\x1b[31msecond\x1b[0m"}},
	}
	var out bytes.Buffer

	require.NoError(t, printShowHuman(&out, response, "example-workspace", fields, showView{}))
	plain := textsafe.StripANSI(out.String())
	prefix := "01COMMENT user-b: "
	assert.Contains(t, plain, prefix+"first\n"+strings.Repeat(" ", ansi.StringWidth(prefix))+"second\n")
	assert.Contains(t, out.String(), "\x1b[31mfirst\x1b[0m")
	assert.Contains(t, out.String(), "\x1b[31msecond\x1b[0m")
}

func TestShowCommentTeammatesRemainSeparateAndVisible(t *testing.T) {
	var response showResponseForCLI
	require.NoError(t, json.Unmarshal([]byte(`{
      "issue":{"short_id":"abc4","uid":"01TEST","title":"title","status":"open","author":"coordinator"},
      "comments":[
        {"uid":"01COMMENT1","author":"coordinator","teammate":"teammate-1","body":"first","created_at":"2026-09-13T12:00:00Z"},
        {"uid":"01COMMENT2","author":"coordinator","teammate":"teammate-2","body":"second","created_at":"2026-09-13T12:01:00Z"}
      ]
    }`), &response))

	var human bytes.Buffer
	require.NoError(t, printShowHuman(&human, response, "example-workspace", nil, showView{}))
	assert.Contains(t, human.String(), "01COMMENT1 coordinator / teammate-1: first")
	assert.Contains(t, human.String(), "01COMMENT2 coordinator / teammate-2: second")

	var agent bytes.Buffer
	require.NoError(t, printShowAgent(&agent, response, "example-workspace", "show", showView{}))
	assert.Contains(t, agent.String(), "author=coordinator teammate=teammate-1 created_at=2026-09-13T12:00:00Z")
	assert.Contains(t, agent.String(), "author=coordinator teammate=teammate-2 created_at=2026-09-13T12:01:00Z")
}

func TestRenderAndPrintShowHumanDoesNotPrintPartialRecord(t *testing.T) {
	var response showResponseForCLI
	require.NoError(t, json.Unmarshal([]byte(`{
      "issue":{"short_id":"abc4","uid":"01TEST","title":"title","body":"body","status":"open","author":"user-a"},
      "comments":[{"uid":"01COMMENT","author":"user-b","body":"comment"}]
    }`), &response))
	renderer := &recordingShowMarkdownRenderer{failAt: 2}
	var out bytes.Buffer

	err := renderAndPrintShowHuman(
		t.Context(), &out, response, "example-workspace", renderer, 80, showView{},
	)
	require.Error(t, err)
	assert.Empty(t, out.String())
}

func TestShowRenderBuiltinFormatsMarkdownFields(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := createShowMarkdownFixture(t, env, dir, pid)
	clitest.StubIsTTY(t, true)
	t.Setenv("NO_COLOR", "1")
	output, err := os.CreateTemp(t.TempDir(), "show-output-*")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, output.Close()) })

	cmd := clitest.NewRootCmd()
	cmd.SetOut(output)
	cmd.SetErr(output)
	cmd.SetArgs([]string{"--workspace", dir, "show", ref, "--render"})
	cmd.SetContext(clitest.ContextWithBaseURL(t.Context(), env.URL))
	require.NoError(t, cmd.Execute())
	require.NoError(t, output.Sync())
	_, err = output.Seek(0, io.SeekStart)
	require.NoError(t, err)
	got, err := io.ReadAll(output)
	require.NoError(t, err)

	text := string(got)
	assert.Contains(t, text, "Description")
	assert.Contains(t, text, "- comment item")
	assert.NotContains(t, text, "## Description")
	assert.Contains(t, text, "--- comments ---")
}

func TestShow_RendersLabelsAndLinksSections(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	parent := clitest.CreateIssue(t, env, pid, "parent")
	child := clitest.CreateIssue(t, env, pid, "child")
	// Two labels so we exercise the comma-join.
	for _, label := range []string{"bug", "area:ui"} {
		clitest.RunCLI(t, env, dir, "label", "add", child, label)
	}
	clitest.CreateLinkViaHTTP(t, env, pid, child, "parent", parent)

	out := clitest.RunCLI(t, env, dir, "show", child)
	// Exact section headers and comma-joined label rendering.
	assert.Contains(t, out, "--- labels ---")
	assert.Contains(t, out, "area:ui, bug")
	// Links section: viewer (child) is on the "from" side of (from=child parent to=parent)
	// so it reads "parent: <parent_short_id>" — its parent is the parent issue.
	assert.Contains(t, out, "--- links ---")
	assert.Contains(t, out, "parent: "+parent)
}

func TestShow_AgentOutputRendersIssueBodyLabelsAndComments(t *testing.T) {
	t.Setenv("KATA_TEAMMATE", "")
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	type createResp struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}
	created := clitest.PostJSON[createResp](t, env.URL+"/api/v1/projects/"+clitest.Itoa(pid)+"/issues",
		map[string]any{
			"actor":    "tester",
			"title":    "Safari callback",
			"body":     "Safari can double-submit the callback.",
			"priority": int64(2),
			"labels":   []string{"bug", "safari"},
		})
	clitest.RunCLI(t, env, dir, "--as", "tester", "comment", created.Issue.ShortID, "--body", "Reproduced on macOS.")

	out := clitest.RunCLI(t, env, dir, "--agent", "show", created.Issue.ShortID)

	assert.Contains(t, out, "OK show "+created.Issue.ShortID+"\n")
	assert.Contains(t, out, "Issue: "+created.Issue.ShortID+" \"Safari callback\"\n")
	assert.Contains(t, out, "Status: open\n")
	assert.Contains(t, out, "Labels: bug,safari\n")
	assert.Contains(t, out, "Priority: 2\n")
	assert.Contains(t, out, "Body:\n```text\nSafari can double-submit the callback.\n```\n")
	assert.Regexp(t, regexp.MustCompile(`(?m)^- uid=[0-9A-HJKMNP-TV-Z]{26} author=tester handle=c:[0-9a-hjkmnp-tv-z]{6,26} issue_uid=[0-9A-HJKMNP-TV-Z]{26} issue_short_id=[0-9a-z]{4,26} attributed_teammate="" creation="attribution=legacy source=tester" created_at=[^ \n]+ author_filter=tester$`), out)
	assert.Contains(t, out, "\n```text\nReproduced on macOS.\n```")
	assert.NotContains(t, out, "Owner:")
}

func TestShow_AgentOutputOmitsMissingContentRevision(t *testing.T) {
	var response showResponseForCLI
	require.NoError(t, json.Unmarshal([]byte(`{"issue":{"short_id":"abc4","revision":2}}`), &response))

	var out bytes.Buffer
	require.NoError(t, printShowAgent(&out, response, "example-workspace", "show", showView{}))
	assert.Contains(t, out.String(), "Revision: 2\n")
	assert.NotContains(t, out.String(), "Content-Revision:")
}

func TestShow_AgentOutputIncludesRevision(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "revision task")
	clitest.RunCLI(t, env, dir, "meta", "set", ref, "work.attention", "needs-human")

	out := clitest.RunCLI(t, env, dir, "--agent", "show", ref)

	assert.Contains(t, out, "Revision: 2\nContent-Revision: 0\n")

	clitest.RunCLI(t, env, dir, "edit", ref, "--body", "Updated draft")
	out = clitest.RunCLI(t, env, dir, "--agent", "show", ref)
	assert.Contains(t, out, "Revision: 2\nContent-Revision: 1\n")
}

func TestShowDisplaysTimedAssignmentExpiry(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "timed assignment")
	clitest.RunCLIAs(t, env, dir, "worker", "claim", ref, "--ttl", "2m")

	human := clitest.RunCLI(t, env, dir, "show", ref)
	agent := clitest.RunCLI(t, env, dir, "--agent", "show", ref)

	assert.Contains(t, human, "owner: worker until ")
	assert.Contains(t, agent, "Owner: worker\n")
	assert.Regexp(t, `(?m)^Assignment-Expires-On: \d{4}-\d{2}-\d{2}T`, agent)
}

func TestShow_AgentOutputLinkRowsUseExistingLinkResponseFields(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	blocker := clitest.CreateIssue(t, env, pid, "blocker")
	blocked := clitest.CreateIssue(t, env, pid, "blocked title")
	clitest.CreateLinkViaHTTP(t, env, pid, blocker, "blocks", blocked)

	out := clitest.RunCLI(t, env, dir, "--agent", "show", blocker)

	assert.Contains(t, out, "Links:\n")
	assert.Contains(t, out, "- type=blocks issue="+blocked)
	assert.NotContains(t, out, `title="blocked title"`)
}

func TestShow_AgentOutputLinkRowsUsePOVLabels(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	blocker := clitest.CreateIssue(t, env, pid, "blocker")
	blocked := clitest.CreateIssue(t, env, pid, "blocked")
	clitest.CreateLinkViaHTTP(t, env, pid, blocker, "blocks", blocked)

	out := clitest.RunCLI(t, env, dir, "--agent", "show", blocked)

	assert.Contains(t, out, "- type=blocked-by issue="+blocker)
	assert.NotContains(t, out, "- type=blocks issue="+blocker)
}

func TestShow_NoClaimLineOnNonFederatedUnclaimedIssue(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "plain issue")

	out := clitest.RunCLI(t, env, dir, "show", ref)
	assert.NotContains(t, out, "lease:")
}

func TestShow_ActiveHardClaimRendersOneClaimLine(t *testing.T) {
	env, dir, _, ref := clitest.SetupFederatedHubIssue(t, "claimed issue")
	clitest.RunCLIAs(t, env, dir, "alice", "federation", "lease", "acquire", ref)

	out := clitest.RunCLI(t, env, dir, "show", ref)

	lines := leaseLines(out)
	require.Len(t, lines, 1)
	assert.Contains(t, lines[0], "lease: alice from instance ")
	assert.Contains(t, lines[0], "(hard)")
}

func TestShow_PendingClaimsRenderPendingNewestFirst(t *testing.T) {
	env, dir, pid, ref := clitest.SetupFederatedHubIssue(t, "pending issue")
	oldAt := time.Date(2026, 5, 23, 12, 0, 0, 0, time.UTC)
	newAt := oldAt.Add(2 * time.Minute)
	enqueueCLIPendingClaim(t, env.DB, pid, ref, "oldest", oldAt)
	enqueueCLIPendingClaim(t, env.DB, pid, ref, "newest", newAt)

	out := clitest.RunCLI(t, env, dir, "show", ref)

	lines := leaseLines(out)
	require.Equal(t, []string{
		"lease: newest pending",
		"lease: oldest pending",
	}, lines)
}

func TestShow_UnreachableHubRendersCachedTimedClaimAndPending(t *testing.T) {
	ctx := t.Context()
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	created := clitest.CreateIssueViaHTTPFull(t, env, dir, "cached claim")
	clitest.EnableSpokeClaims(t, env, pid)
	hubNow := time.Now().UTC().Add(5 * time.Minute)
	expiresAt := hubNow.Add(29*time.Minute + 30*time.Second)
	require.NoError(t, env.DB.ApplyClaimStatus(ctx, pid, created.UID, db.ClaimStatus{
		Held: true,
		Holder: db.ClaimPrincipal{
			HolderInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4CD",
			Holder:            "cached",
			ClientKind:        "cli",
		},
		Claim: &db.IssueClaim{
			ClaimUID:          "01HZNQ7VFPK1XGD8R5MABCD4CC",
			ProjectID:         pid,
			IssueID:           created.ID,
			IssueUID:          created.UID,
			Holder:            "cached",
			HolderInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4CD",
			ClientKind:        "cli",
			ClaimKind:         "timed",
			AcquiredAt:        hubNow.Add(-time.Minute),
			ExpiresAt:         &expiresAt,
			Revision:          1,
			UpdatedAt:         hubNow,
		},
		HubNow: hubNow,
	}))
	enqueueCLIPendingClaim(t, env.DB, pid, created.ShortID, "pending", hubNow.Add(time.Minute))

	out := clitest.RunCLI(t, env, dir, "show", created.ShortID)

	lines := leaseLines(out)
	require.Len(t, lines, 2)
	assert.Contains(t, lines[0], "lease: cached from instance 01HZNQ7VFPK1XGD8R5MABCD4CD (timed, ")
	assert.Contains(t, lines[0], " left)")
	assert.Equal(t, "lease: pending pending", lines[1])
}

func TestShow_TimedClaimUsesClaimHubNowForTimeLeft(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	created := clitest.CreateIssueViaHTTPFull(t, env, dir, "fresh hub claim")
	hubNow := time.Now().UTC().Add(5 * time.Minute)
	expiresAt := hubNow.Add(29*time.Minute + 30*time.Second)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "Bearer claim-token", r.Header.Get("Authorization"))
		assert.Equal(t, "/api/v1/projects/42/issues/"+created.UID+"/lease", r.URL.Path)
		require.NoError(t, json.NewEncoder(w).Encode(api.ClaimStatusBody{
			Held: true,
			Holder: api.ClaimPrincipalOut{
				HolderInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4EF",
				Holder:            "hub-alice",
				ClientKind:        "cli",
			},
			Claim: &api.IssueClaimOut{
				ClaimUID:          "01HZNQ7VFPK1XGD8R5MABCD4EE",
				ProjectID:         42,
				IssueUID:          created.UID,
				Holder:            "hub-alice",
				HolderInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4EF",
				ClientKind:        "cli",
				ClaimKind:         "timed",
				AcquiredAt:        hubNow.Add(-time.Minute),
				ExpiresAt:         &expiresAt,
				Revision:          1,
				UpdatedAt:         hubNow,
			},
			HubNow: hubNow,
		}))
	}))
	t.Cleanup(hub.Close)
	clitest.EnableSpokeClaimsTo(t, env, pid, hub.URL, 42)

	out := clitest.RunCLI(t, env, dir, "show", created.ShortID)

	lines := leaseLines(out)
	require.Len(t, lines, 1)
	assert.Equal(t, "lease: hub-alice from instance 01HZNQ7VFPK1XGD8R5MABCD4EF (timed, 29m left)", lines[0])
}

func TestShow_JSONIncludesClaimFields(t *testing.T) {
	env, dir, pid, ref := clitest.SetupFederatedHubIssue(t, "json claim issue")
	clitest.RunCLIAs(t, env, dir, "alice", "federation", "lease", "acquire", ref)
	enqueueCLIPendingClaim(t, env.DB, pid, ref, "pending", time.Now().UTC())

	out := clitest.RunCLI(t, env, dir, "--json", "show", ref)

	var body map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(out), &body))
	assert.Contains(t, body, "lease")
	assert.Contains(t, body, "pending_leases")
	assert.Contains(t, body, "lease_hub_now")
}

func TestShow_ClaimViolationsRenderForFederatedIssueAndJSONCount(t *testing.T) {
	env, dir, pid, ref := clitest.SetupFederatedHubIssue(t, "violated issue")
	actor := "Ana [member:11111111-1111-4111-8111-111111111111; enrollment:11111111-1111-4111-8111-111111111111]"
	ctx := t.Context()
	issue, err := env.DB.IssueByShortID(ctx, pid, ref, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, err = env.DB.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: pid,
		IssueRef:  ref,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: clitest.CLIViolationSpokeUID,
			Holder:            "holder",
			ClientKind:        "cli",
		},
		ClaimKind: "hard",
		Now:       time.Date(2026, 5, 24, 12, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	for i := range int64(4) {
		clitest.IngestCLIClaimViolation(t, env, pid, issue, actor, "issue.updated", 20+i)
	}

	out := clitest.RunCLI(t, env, dir, "show", ref)

	lines := claimViolationLines(out)
	require.Len(t, lines, 3)
	assert.Contains(t, lines[0], "lease violation: ")
	assert.Contains(t, lines[0], " issue.updated by Ana from instance "+clitest.CLIViolationSpokeUID+" ")
	assert.Contains(t, lines[0], "(uncovered_work)")
	assert.NotContains(t, out, "lease violations: 4")
	assert.NotContains(t, out, "member:")

	jsonOut := clitest.RunCLI(t, env, dir, "--json", "show", ref)
	var body struct {
		ClaimViolationCount int `json:"lease_violation_count"`
		ClaimViolations     []struct {
			OffendingEventType        string `json:"offending_event_type"`
			OffendingOriginInstanceID string `json:"offending_origin_instance_uid"`
			Actor                     string `json:"actor"`
			Reason                    string `json:"reason"`
		} `json:"lease_violations"`
	}
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &body))
	assert.Equal(t, 4, body.ClaimViolationCount)
	require.Len(t, body.ClaimViolations, 3)
	assert.Equal(t, "issue.updated", body.ClaimViolations[0].OffendingEventType)
	assert.Equal(t, clitest.CLIViolationSpokeUID, body.ClaimViolations[0].OffendingOriginInstanceID)
	assert.Equal(t, actor, body.ClaimViolations[0].Actor)
	agent := clitest.RunCLI(t, env, dir, "--agent", "show", ref)
	assert.Contains(t, agent, "actor=Ana")
	assert.NotContains(t, agent, "member:")
	assert.Equal(t, "uncovered_work", body.ClaimViolations[0].Reason)
}

// TestShow_LinkLabelInvertsOnToSide verifies that when show runs against
// the link's "to" side, the rendered LABEL inverts to read from the
// viewer's perspective: the parent slot's "to" end is the parent of
// the "from" end, so from the parent's POV (parent of child), the link
// reads "child: <child_short_id>".
func TestShow_LinkLabelInvertsOnToSide(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	parent := clitest.CreateIssue(t, env, pid, "parent")
	child := clitest.CreateIssue(t, env, pid, "child")
	// child → parent stores (from=child, to=parent). Showing parent puts
	// us on the to side.
	clitest.CreateLinkViaHTTP(t, env, pid, child, "parent", parent)

	out := clitest.RunCLI(t, env, dir, "show", parent)
	assert.Contains(t, out, "child: "+child,
		"showing the parent issue must label the link as `child` from its POV")
}

func TestShow_AcceptsBareUIDAndQualified(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	created := clitest.CreateIssueViaHTTPFull(t, env, dir, "uid target")
	_ = pid // pid not needed; we resolve via created.ShortID

	for _, ref := range []string{created.ShortID, "kata#" + created.ShortID, created.UID} {
		out := clitest.RunCLI(t, env, dir, "show", ref)
		assert.Contains(t, out, "uid target", "ref %s", ref)
	}
}

// TestShow_LegacyNumberFails pins that bare numeric refs no longer resolve.
// The ResolveRef helper rejects them up-front with a guidance message.
func TestShow_LegacyNumberFails(t *testing.T) {
	env, dir, _ := clitest.SetupCLIWorkspace(t)
	_, err := clitest.RunCLICapture(t, env, dir, "show", "1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "legacy issue number")
}

// TestShow_BareRefHonorsProjectFlagOutsideWorkspace pins that --project
// is consulted by ResolveRef as the fallback project name for bare
// refs when the workspace has no .kata.toml binding. Earlier the code
// passed only WorkspaceProjectName(start) so --project was ignored and
// the user got "no project bound to this workspace" even though they
// had explicitly named one.
func TestShow_BareRefHonorsProjectFlagOutsideWorkspace(t *testing.T) {
	env, dir, _ := clitest.SetupCLIWorkspace(t)
	created := clitest.CreateIssueViaHTTPFull(t, env, dir, "ref outside workspace")

	// Use a fresh temp dir with no .kata.toml so WorkspaceProjectName
	// returns "". The --project flag must supply the project binding
	// ResolveRef needs to resolve the bare short_id.
	outside := t.TempDir()
	out := clitest.RunCLI(t, env, outside, "--project", "kata", "show", created.ShortID)
	assert.Contains(t, out, "ref outside workspace")
}

func leaseLines(out string) []string {
	lines := []string{}
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "lease: ") {
			lines = append(lines, line)
		}
	}
	return lines
}

func claimViolationLines(out string) []string {
	lines := []string{}
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "lease violation: ") {
			lines = append(lines, line)
		}
	}
	return lines
}

func enqueueCLIPendingClaim(
	t *testing.T,
	store *sqlitestore.Store,
	projectID int64,
	ref string,
	holder string,
	at time.Time,
) db.PendingClaimRequest {
	t.Helper()
	pending, err := store.EnqueuePendingClaim(t.Context(), db.PendingClaimParams{
		ProjectID: projectID,
		IssueRef:  ref,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: store.InstanceUID(),
			Holder:            holder,
			ClientKind:        "cli",
		},
		ClaimKind: "hard",
		Now:       at,
	})
	require.NoError(t, err)
	return pending
}

// TestPeerRefForDisplay_SanitizesHostileQualifiedRef pins the terminal
// boundary for link-peer refs: QualifiedID embeds a project name, which is
// user-supplied data (and reaches the DB unvalidated via crafted import
// envelopes), so the human render path must strip ANSI/control sequences
// the same way titles and authors already do. JSON output does not go
// through this helper and keeps the daemon's raw bytes.
func TestPeerRefForDisplay_SanitizesHostileQualifiedRef(t *testing.T) {
	hostile := cli.LinkPeerForCLI{
		UID:         "01TESTPEERAAAAAAAAAAAAAAAA",
		ShortID:     "abc4",
		Project:     "evil\x1b]0;pwned\x07proj",
		QualifiedID: "evil\x1b]0;pwned\x07proj#abc4",
	}
	got := cli.PeerRefForDisplay(hostile, "hub-project")
	assert.NotContains(t, got, "\x1b", "ANSI escapes must not reach the terminal")
	assert.NotContains(t, got, "\x07", "BEL must not reach the terminal")
	assert.Contains(t, got, "#abc4", "the ref itself must survive sanitization")
}

func TestShow_JSONIssueCarriesLabelStrings(t *testing.T) {
	env, dir, _, ref := clitest.SetupWorkspaceWithIssue(t, "labelled")
	clitest.RunCLI(t, env, dir, "label", "add", ref, "needs-review")

	out := clitest.RunCLI(t, env, dir, "show", ref, "--json")
	var shown struct {
		Issue struct {
			Labels []string `json:"labels"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &shown))
	assert.Equal(t, []string{"needs-review"}, shown.Issue.Labels)
}
func TestBriefReusesShowAgentPacket(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "brief task")
	clitest.RunCLI(t, env, dir, "meta", "set", ref, "work.attention", "needs-human")

	out := clitest.RunCLI(t, env, dir, "--agent", "brief", ref)

	assert.Contains(t, out, "OK brief "+ref+"\n")
	assert.Contains(t, out, "Issue: "+ref+" \"brief task\"\n")
	assert.Contains(t, out, "work.attention")
}

func TestBriefIncludesParentBodyAndBlockerState(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	created := clitest.PostJSON[struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}](t, env.URL+"/api/v1/projects/"+clitest.Itoa(pid)+"/issues", map[string]any{"actor": "tester", "title": "parent task", "body": "parent specification"})
	parent := created.Issue.ShortID
	child := clitest.CreateIssue(t, env, pid, "child task")
	blocker := clitest.CreateIssue(t, env, pid, "blocking task")
	clitest.CreateLinkViaHTTP(t, env, pid, child, "parent", parent)
	clitest.CreateLinkViaHTTP(t, env, pid, blocker, "blocks", child)

	out := clitest.RunCLI(t, env, dir, "--agent", "brief", child)

	assert.Contains(t, out, "Parent body:")
	assert.Contains(t, out, "parent specification")
	assert.Contains(t, out, "kind=blocked-by")
	assert.Contains(t, out, "status=open")
}

func TestBriefAgentWrapsParentBodyAndCountsItTowardTheCommentIndex(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("KATA_AGENT_LINE_WIDTH", "80")
	t.Setenv("KATA_AGENT_INDEX_THRESHOLD", "8192")
	parentBody := strings.TrimSpace(strings.Repeat("alpha beta gamma ", 420)) // 7,139 bytes on one line
	parent, _ := createShowFlagsIssue(t, env, pid, parentBody)
	child, _ := createShowFlagsIssue(t, env, pid, "short child body", "first child comment", "last child comment")
	clitest.CreateLinkViaHTTP(t, env, pid, child.ShortID, "parent", parent.ShortID)

	out := clitest.RunCLI(t, env, dir, "--agent", "brief", child.ShortID)

	// The child's own record is far below the threshold; only the brief
	// section pushes the output over it.
	index := strings.Index(out, "Comment-Index:\n")
	require.GreaterOrEqual(t, index, 0, "brief output past the threshold lists its comments:\n%s", out)
	assert.Less(t, index, strings.Index(out, "\nBrief context:\n"))
	assert.Contains(t, out, "Hint: ")
	assert.Contains(t, out, "\nParent body:\nBody-Wrapped: true\n```text\n")
}

func TestBriefReadingListAndFindings(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	ref := clitest.CreateIssue(t, env, pid, "work item")
	clitest.RunCLI(t, env, dir, "meta", "set", "--json-value", ref, "context.paths", `[".kata.toml","missing.md","../other"]`)
	clitest.RunCLI(t, env, dir, "meta", "set", "--json-value", ref, "context.urls", `["https://example.com/spec"]`)
	clitest.RunCLI(t, env, dir, "comment", ref, "--body", "inspect this")
	var result struct {
		Context struct {
			Paths []struct {
				Path   string
				Exists *bool
			}
			URLs     []string
			Findings []string
		}
		Comments []struct{ UID string }
	}
	require.NoError(t, json.Unmarshal([]byte(clitest.RunCLI(t, env, dir, "brief", ref, "--json")), &result))
	require.Len(t, result.Context.Paths, 3)
	assert.Equal(t, filepath.Join(dir, ".kata.toml"), result.Context.Paths[0].Path)
	assert.Equal(t, new(true), result.Context.Paths[0].Exists)
	assert.Equal(t, new(false), result.Context.Paths[1].Exists)
	assert.Nil(t, result.Context.Paths[2].Exists)
	assert.Equal(t, []string{"https://example.com/spec"}, result.Context.URLs)
	assert.Contains(t, clitest.RunCLI(t, env, dir, "brief", ref, "--agent"), "reading_url=https://example.com/spec")
	require.Len(t, result.Comments, 1)
	assert.Equal(t, []string{result.Comments[0].UID}, result.Context.Findings)
	clitest.RunCLI(t, env, dir, "comment", ref, "--confirm", result.Comments[0].UID, "--body", "Confirmed the described behavior using the supplied fixture.")
	assert.NotContains(t, clitest.RunCLI(t, env, dir, "brief", ref, "--agent"), "open_finding=")
	assert.NotContains(t, clitest.RunCLI(t, env, dir, "show", ref, "--agent"), "Brief context:")
}

func TestBriefPathsRequireMatchingProject(t *testing.T) {
	_, dir, _ := clitest.SetupCLIWorkspace(t)
	cli.Flags.Workspace = dir
	paths := briefPaths([]string{".kata.toml", "missing"}, "other-project")
	require.Equal(t, ".kata.toml", paths[0].Path)
	require.Nil(t, paths[0].Exists)
	require.Nil(t, paths[1].Exists)
	paths = briefPaths([]string{".kata.toml"}, "")
	require.Equal(t, ".kata.toml", paths[0].Path)
	require.Nil(t, paths[0].Exists)
}
