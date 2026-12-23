package issuecmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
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
	"go.kenn.io/kata/internal/brief"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/commentref"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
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

func respondMarkdownIssue(d *clitest.FakeDaemon) {
	issue := fakeStoredIssue("abc4", "rendered fields", func(i *db.Issue) { i.Body = "## Description" })
	respondShow(d, fakeShow(issue, func(b *api.ShowIssueResponseBody) {
		b.Comments = []api.CommentOut{fakeComment(issue, 1, "- comment item")}
	}))
}

func TestShowRenderRejectsStructuredModes(t *testing.T) {
	for _, mode := range []string{"--json", "--agent"} {
		t.Run(mode, func(t *testing.T) {
			_, _, err := clitest.NewFakeDaemon(t).Run(mode, "show", "abc4", "--render")
			cliErr := clitest.RequireCLIError(t, err, cli.ExitUsage)
			assert.Equal(t, cli.KindUsage, cliErr.Kind)
			assert.Contains(t, cliErr.Message, "--render requires human output")
		})
	}
}

func TestShowRenderNonTTYKeepsPlainOutputAndSkipsDisplayConfig(t *testing.T) {
	d := newBoundFakeDaemon(t)
	respondMarkdownIssue(d)
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[display]
markdown_renderer = "not-an-array"
future_option = true
`), 0o600))

	rendered := d.Output("show", "abc4", "--render")
	assert.Equal(t, d.Output("show", "abc4"), rendered)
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
	d := newBoundFakeDaemon(t)
	respondMarkdownIssue(d)
	clitest.StubIsTTY(t, true)
	t.Setenv("KATA_TELEMETRY_ENABLED", "0") // A terminal counts as a person's use.
	t.Setenv("NO_COLOR", "1")
	output, err := os.CreateTemp(t.TempDir(), "show-output-*")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, output.Close()) })

	cmd := clitest.NewRootCmd()
	cmd.SetOut(output)
	cmd.SetErr(output)
	cmd.SetArgs([]string{"show", "abc4", "--render"})
	cmd.SetContext(d.Context())
	require.NoError(t, cmd.Execute())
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

func TestShowOutput(t *testing.T) {
	plain := fakeShow(fakeStoredIssue("abc4", "plain issue"))
	issue := fakeStoredIssue("abc4", "full issue", func(i *db.Issue) {
		i.Body, i.Owner, i.AssignmentExpiresOn, i.Priority, i.Revision = "Two\nlines.", new("worker"), new(fakeTime), new(int64(2)), 5
		i.Metadata = `{"work.branch":"feature/x","work.attention":"stuck"}`
	})
	full := fakeShow(issue, func(b *api.ShowIssueResponseBody) {
		b.Issue.Labels = []string{"area:ui", "bug"}
		b.Labels = []db.IssueLabel{{Label: "area:ui"}, {Label: "bug"}}
		self := fakeLinkPeer("abc4", fakeProjectName)
		// Each link type is stored in one direction, and show names it from the
		// side of the issue that it prints.
		b.Links = []api.LinkOut{
			{Type: "parent", From: self, To: fakeLinkPeer("aaa1", fakeProjectName)},
			{Type: "parent", From: fakeLinkPeer("bbb2", fakeProjectName), To: self},
			{Type: "blocks", From: self, To: fakeLinkPeer("ccc3", fakeProjectName)},
			{Type: "blocks", From: fakeLinkPeer("ddd4", fakeProjectName), To: self},
			{Type: "related", From: self, To: fakeLinkPeer("eee5", fakeTargetName)},
		}
	})
	for _, tc := range []struct {
		name string
		args []string
		body api.ShowIssueResponse
		want string
	}{
		{"plain", nil, plain, "abc4  plain issue  [open]  by tester\n"},
		{"plain for agents", []string{"--agent"}, plain, "OK show abc4\nIssue: abc4 \"plain issue\"\nStatus: open\nRevision: 1\nBody:\n```text\n\n```\n"},
		{"full", nil, full, "abc4  full issue  [open]  by tester\nowner: worker until 2026-05-24T12:00:00Z\n" +
			"\nTwo\nlines.\n" +
			"\n--- labels ---\narea:ui, bug\n" +
			"\n--- links ---\nparent: aaa1\nchild: bbb2\nblocks: ccc3\nblocked-by: ddd4\nrelated: target-project#eee5\n" +
			"\n--- metadata ---\nwork.attention = \"stuck\"\nwork.branch = \"feature/x\"\n"},
		{"full for agents", []string{"--agent"}, full, "OK show abc4\nIssue: abc4 \"full issue\"\nStatus: open\nOwner: worker\n" +
			"Assignment-Expires-On: 2026-05-24T12:00:00Z\nLabels: area:ui,bug\nPriority: 2\nRevision: 5\n" +
			"Metadata:\n" + `- key=work.attention value="\"stuck\""` + "\n" + `- key=work.branch value="\"feature/x\""` + "\n" +
			"Body:\n```text\nTwo\nlines.\n```\n" +
			"Links:\n- type=parent issue=aaa1\n- type=child issue=bbb2\n- type=blocks issue=ccc3\n- type=blocked-by issue=ddd4\n- type=related issue=target-project#eee5\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			respondShow(d, tc.body)
			assert.Equal(t, tc.want, d.Output(append(tc.args, "show", "abc4")...))
		})
	}
}

func TestShow_AgentOutputRendersIssueBodyLabelsAndComments(t *testing.T) {
	t.Setenv("KATA_TEAMMATE", "")
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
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
	realdaemon.RunCLI(t, env, dir, "--as", "tester", "comment", created.Issue.ShortID, "--body", "Reproduced on macOS.")

	out := realdaemon.RunCLI(t, env, dir, "--agent", "show", created.Issue.ShortID)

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

func TestShowLeaseOutput(t *testing.T) {
	// The hub clock runs a year ahead of this one, so only it gives this time left.
	hubNow := time.Now().UTC().AddDate(1, 0, 0)
	timed := &api.IssueClaimOut{Holder: "hub-alice", HolderInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4EF", ClaimKind: "timed", ExpiresAt: new(hubNow.Add(29*time.Minute + 30*time.Second))}
	hard := &api.IssueClaimOut{Holder: "alice", HolderInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4EF", ClaimKind: "hard"}
	pending := []api.PendingClaimOut{{Holder: "newest"}, {Holder: "oldest"}}
	violations := []api.ClaimViolationOut{{
		OffendingEventType: "issue.updated", OffendingOriginInstanceUID: clitest.CLIViolationSpokeUID, Reason: "uncovered_work", At: fakeTime,
		Actor: "Ana [member:11111111-1111-4111-8111-111111111111; enrollment:11111111-1111-4111-8111-111111111111]",
	}}
	for _, tc := range []struct {
		name         string
		edit         func(*api.ShowIssueResponseBody)
		human, agent string
	}{
		{"hard", func(b *api.ShowIssueResponseBody) { b.Lease = hard },
			"lease: alice from instance 01HZNQ7VFPK1XGD8R5MABCD4EF (hard)\n",
			"- lease=active holder=alice holder_instance=01HZNQ7VFPK1XGD8R5MABCD4EF kind=hard\n"},
		{"timed and pending", func(b *api.ShowIssueResponseBody) { b.Lease, b.LeaseHubNow, b.PendingLeases = timed, &hubNow, pending },
			"lease: hub-alice from instance 01HZNQ7VFPK1XGD8R5MABCD4EF (timed, 29m left)\nlease: newest pending\nlease: oldest pending\n",
			`- lease=active holder=hub-alice holder_instance=01HZNQ7VFPK1XGD8R5MABCD4EF kind="timed, 29m left"` + "\n- lease=pending holder=newest\n- lease=pending holder=oldest\n"},
		{"violation", func(b *api.ShowIssueResponseBody) {
			b.LeaseViolations, b.LeaseViolationCount = violations, new(int64(4))
		},
			"lease violation: 2026-05-24T12:00:00Z issue.updated by Ana from instance " + clitest.CLIViolationSpokeUID + " (uncovered_work)\n",
			"- lease_violation=2026-05-24T12:00:00Z event=issue.updated actor=Ana offending_instance=" + clitest.CLIViolationSpokeUID + " reason=uncovered_work\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			respondShow(d, fakeShow(fakeStoredIssue("abc4", "claimed issue"), tc.edit))
			assert.Equal(t, "abc4  claimed issue  [open]  by tester\n"+tc.human, d.Output("show", "abc4"))
			assert.Equal(t, "OK show abc4\nIssue: abc4 \"claimed issue\"\nStatus: open\nRevision: 1\n"+tc.agent+"Body:\n```text\n\n```\n",
				d.Output("--agent", "show", "abc4"))
		})
	}
}

// A reference can name its project. Otherwise --project does, and then the folder.
func TestShowResolvesTheReference(t *testing.T) {
	uid := fakeUID("abc4")
	for _, tc := range []struct {
		name, folder string
		args         []string
		project, ref string
	}{
		{"short ID", fakeProjectName, []string{"abc4"}, fakeProjectName, "abc4"},
		{"UID", fakeProjectName, []string{uid}, fakeProjectName, uid},
		{"qualified", fakeProjectName, []string{"other-project#abc4"}, "other-project", "abc4"},
		{"project flag in an unbound folder", "", []string{"abc4", "--project", "other-project"}, "other-project", "abc4"},
		{"project flag in a bound folder", fakeProjectName, []string{"abc4", "--project", "other-project"}, "other-project", "abc4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newFakeDaemon(t)
			if tc.folder != "" {
				require.NoError(t, config.WriteProjectConfig(d.Dir, tc.folder))
			}
			respondResolve(d, tc.project)
			respondShow(d, fakeShow(fakeStoredIssue("abc4", "uid target")))
			assert.Contains(t, d.Output(append([]string{"show"}, tc.args...)...), "uid target")
			var sent api.ResolveProjectRequest
			d.Request("POST", "/api/v1/projects/resolve").Decode(t, &sent.Body)
			assert.Equal(t, tc.project, sent.Body.Name)
			d.Request("GET", fakeIssuePathIn(fakeProjectID, tc.ref))
		})
	}
}

func TestShowRejectsALegacyNumberBeforeAnyRequest(t *testing.T) {
	_, _, err := clitest.NewFakeDaemon(t).Run("--project", fakeProjectName, "show", "1")
	assert.Contains(t, clitest.RequireCLIError(t, err, cli.ExitValidation).Message, "legacy issue number")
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

// brief prints the show record under its own header, then its own section.
func TestBriefReusesShowAgentPacket(t *testing.T) {
	d := newBoundFakeDaemon(t)
	respondShow(d, fakeShow(fakeStoredIssue("abc4", "brief task", func(i *db.Issue) { i.Metadata = `{"work.attention":"needs-human"}` })))

	record, isShow := strings.CutPrefix(d.Output("--agent", "show", "abc4"), "OK show ")
	require.True(t, isShow)
	out := d.Output("--agent", "brief", "abc4")
	section, sameRecord := strings.CutPrefix(out, "OK brief "+record)
	require.True(t, sameRecord, out)
	assert.True(t, strings.HasPrefix(section, "\nBrief context:\n"), section)
	assert.Contains(t, section, "\nHandoff and closure:\n")
}

func TestBriefIncludesParentBodyAndBlockerState(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	created := clitest.PostJSON[struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}](t, env.URL+"/api/v1/projects/"+clitest.Itoa(pid)+"/issues", map[string]any{"actor": "tester", "title": "parent task", "body": "parent specification"})
	parent := created.Issue.ShortID
	child := realdaemon.CreateIssue(t, env, pid, "child task")
	blocker := realdaemon.CreateIssue(t, env, pid, "blocking task")
	realdaemon.CreateLinkViaHTTP(t, env, pid, child, "parent", parent)
	realdaemon.CreateLinkViaHTTP(t, env, pid, blocker, "blocks", child)

	out := realdaemon.RunCLI(t, env, dir, "--agent", "brief", child)

	assert.Contains(t, out, "Parent body:")
	assert.Contains(t, out, "parent specification")
	assert.Contains(t, out, "kind=blocked-by")
	assert.Contains(t, out, "status=open")
}

func TestBriefAgentWrapsParentBodyAndCountsItTowardTheCommentIndex(t *testing.T) {
	d := newBoundFakeDaemon(t)
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("KATA_AGENT_LINE_WIDTH", "80")
	t.Setenv("KATA_AGENT_INDEX_THRESHOLD", "8192")
	parent := fakeStoredIssue("def5", "parent", func(i *db.Issue) {
		i.Body = strings.TrimSpace(strings.Repeat("alpha beta gamma ", 420)) // 7,139 bytes on one line
	})
	d.Respond("GET /api/v1/issues/"+parent.UID, fakeShow(parent))
	child := fakeStoredIssue("abc4", "child", func(i *db.Issue) { i.Body = "short child body" })
	respondShow(d, fakeShow(child, func(b *api.ShowIssueResponseBody) {
		b.Comments = []api.CommentOut{fakeComment(child, 1, "first child comment"), fakeComment(child, 2, "last child comment")}
		b.Links = []api.LinkOut{{Type: "parent", From: fakeLinkPeer("abc4", fakeProjectName), To: fakeLinkPeer("def5", fakeProjectName)}}
	}))

	assert.NotContains(t, d.Output("--agent", "show", "abc4"), "Comment-Index:")
	out := d.Output("--agent", "brief", "abc4")

	// The child's own record is far below the threshold; only the brief
	// section pushes the output over it.
	index := strings.Index(out, "Comment-Index:\n")
	require.GreaterOrEqual(t, index, 0, "brief output past the threshold lists its comments:\n%s", out)
	assert.Less(t, index, strings.Index(out, "\nBrief context:\n"))
	assert.Contains(t, out, "Hint: ")
	assert.Contains(t, out, "\nParent body:\nBody-Wrapped: true\n```text\n")
}

func TestBriefReadingListAndFindings(t *testing.T) {
	d := newBoundFakeDaemon(t)
	issue := fakeStoredIssue("abc4", "work item", func(i *db.Issue) {
		i.Metadata = `{"context.paths":[".kata.toml","missing.md","../other"],"context.urls":["https://example.com/spec"]}`
	})
	open, confirmed := fakeComment(issue, 1, "inspect this"), fakeComment(issue, 2, "already checked")
	confirmed.Backlinks = []commentref.Link{{Kind: "confirm", UID: "01HZNQ7VFPK1XGD8R5MCMT0009"}}
	respondShow(d, fakeShow(issue, func(b *api.ShowIssueResponseBody) { b.Comments = []api.CommentOut{open, confirmed} }))

	var result struct{ Context brief.Context }
	require.NoError(t, json.Unmarshal([]byte(d.Output("--workspace", d.Dir, "brief", "abc4", "--json")), &result))
	assert.Equal(t, []brief.Path{
		{Path: filepath.Join(d.Dir, ".kata.toml"), Exists: new(true)},
		{Path: filepath.Join(d.Dir, "missing.md"), Exists: new(false)},
		{Path: "../other"},
	}, result.Context.Paths)
	assert.Equal(t, []string{"https://example.com/spec"}, result.Context.URLs)
	assert.Equal(t, []string{open.UID}, result.Context.Findings)

	agent := d.Output("brief", "abc4", "--agent")
	assert.Contains(t, agent, "\n- reading_path=../other exists=unknown\n- reading_url=https://example.com/spec\n- open_finding="+open.UID+"\n\n")
	assert.NotContains(t, agent, "open_finding="+confirmed.UID)
}

func TestBriefPathsRequireMatchingProject(t *testing.T) {
	clitest.ResetFlags(t)
	cli.Flags.Workspace = t.TempDir()
	require.NoError(t, config.WriteProjectConfig(cli.Flags.Workspace, fakeProjectName))
	for _, project := range []string{"other-project", ""} {
		assert.Equal(t, []brief.Path{{Path: ".kata.toml"}, {Path: "missing"}}, briefPaths([]string{".kata.toml", "missing"}, project), project)
	}
}
