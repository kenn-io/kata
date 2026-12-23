package issuecmd

import (
	"encoding/json/v2"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

const fakePeerUID = "01HZNQ7VFPK1XGD8R5MABCD4EX"

// A link change needs the project before the edit, so its path has the project ID.
var (
	editPath     = fakeNamedIssuePath("abc4", "")
	editLinkPath = fakeIssuePath("abc4", "")
)

func respondEdit(t *testing.T, d *clitest.FakeDaemon, changes *api.LinkChanges) {
	t.Helper()
	issue := fakeIssue("abc4", "subject")
	var response api.EditIssueResponse
	response.Body.Issue, response.Body.Event, response.Body.Changed, response.Body.Changes = issue.Issue, fakeEventWith(t, issue, nil), true, changes
	d.Respond("PATCH "+editPath, response)
	d.Respond("PATCH "+editLinkPath, response)
}

func TestEditBodySources(t *testing.T) {
	path := filepath.Join(t.TempDir(), "body.md")
	const input = "first `command`\nsecond\n\n"
	clitest.WriteStringFile(t, path, input)
	for _, tc := range []struct {
		name, stdin string
		args        []string
		want        string
	}{
		{"file", "", []string{"--body-file", path}, "first `command`\nsecond"},
		{"stdin", input, []string{"--body-stdin"}, "first `command`\nsecond"},
		{"clear", "", []string{"--body", ""}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			respondEdit(t, d, nil)
			_, stderr, err := clitest.ExecuteRootCaptureWithInput(d.Context(), t, tc.stdin, append([]string{"edit", "abc4"}, tc.args...)...)
			require.NoError(t, err, stderr)
			var got api.EditIssueRequest
			d.Request(http.MethodPatch, editPath).Decode(t, &got.Body)
			assert.Equal(t, new(tc.want), got.Body.Body)
		})
	}
	t.Run("two sources", func(t *testing.T) {
		_, _, err := newBoundFakeDaemon(t).Run("edit", "abc4", "--body", "", "--body-file", path)
		assert.Contains(t, clitest.RequireCLIError(t, err, cli.ExitUsage).Message, "exactly one")
	})
}

// TestEdit_AddsAllFourLinkDirections covers the new add flags on `kata edit`.
// One edit call attaches a parent, a blocks-out, a blocked-by, and a related
// link in a single PATCH; all four must be persisted.
func TestEdit_AddsAllFourLinkDirections(t *testing.T) {
	env, dir := realdaemon.SetupCLIEnv(t)
	pid := clitest.ResolvePIDViaHTTP(t, env.URL, dir)
	subject := realdaemon.CreateIssue(t, env, pid, "subject")
	parent := realdaemon.CreateIssue(t, env, pid, "the-parent")
	blocked := realdaemon.CreateIssue(t, env, pid, "the-blocked")
	blocker := realdaemon.CreateIssue(t, env, pid, "the-blocker")
	peer := realdaemon.CreateIssue(t, env, pid, "the-peer")

	realdaemon.RunCLI(t, env, dir, "edit", subject,
		"--parent", parent,
		"--blocks", blocked,
		"--blocked-by", blocker,
		"--related", peer,
	)

	b := realdaemon.FetchIssueViaHTTP(t, env, pid, subject)
	var sawParent, sawBlocks, sawBlockedBy, sawRelated bool
	for _, l := range b.Links {
		switch l.Type {
		case "parent":
			if l.From.ShortID == subject && l.To.ShortID == parent {
				sawParent = true
			}
		case "blocks":
			switch {
			case l.From.ShortID == subject && l.To.ShortID == blocked:
				sawBlocks = true
			case l.From.ShortID == blocker && l.To.ShortID == subject:
				sawBlockedBy = true
			}
		case "related":
			if (l.From.ShortID == subject && l.To.ShortID == peer) ||
				(l.From.ShortID == peer && l.To.ShortID == subject) {
				sawRelated = true
			}
		}
	}
	assert.True(t, sawParent, "parent link missing")
	assert.True(t, sawBlocks, "blocks link missing")
	assert.True(t, sawBlockedBy, "blocked-by link missing")
	assert.True(t, sawRelated, "related link missing")
}

func TestEditSendsItsChanges(t *testing.T) {
	links := func(delta map[string]any) map[string]any { return map[string]any{"links_delta": delta} }
	for _, tc := range []struct {
		name string
		args []string
		path string
		want map[string]any
	}{
		{"title and owner", []string{"--title", "renamed", "--owner", "worker"}, editPath, map[string]any{"title": "renamed", "owner": "worker"}},
		{"set priority", []string{"--priority", "2"}, editPath, map[string]any{"set_priority": 2.0}},
		{"clear priority", []string{"--priority", "-"}, editPath, map[string]any{"clear_priority": true}},
		{"content revision", []string{"--body", "text", "--expected-content-revision", "0"}, editPath, map[string]any{"body": "text", "expected_content_revision": 0.0}},
		{
			"content revision with a link", []string{"--body", "text", "--related", "d4ex", "--expected-content-revision", "3"}, editLinkPath,
			map[string]any{"body": "text", "expected_content_revision": 3.0, "links_delta": map[string]any{"add_related": []any{"d4ex"}}},
		},
		{
			"every link flag that adds", []string{"--parent", "aaa1", "--blocks", "bbb2", "--blocks", "ccc3", "--blocked-by", "ddd4", "--related", "eee5"}, editLinkPath,
			links(map[string]any{"set_parent": "aaa1", "add_blocks": []any{"bbb2", "ccc3"}, "add_blocked_by": []any{"ddd4"}, "add_related": []any{"eee5"}}),
		},
		{
			"every link flag that removes", []string{"--remove-parent", "aaa1", "--remove-blocks", "bbb2", "--remove-blocked-by", "ddd4", "--remove-related", "eee5"}, editLinkPath,
			links(map[string]any{"remove_parent": "aaa1", "remove_blocks": []any{"bbb2"}, "remove_blocked_by": []any{"ddd4"}, "remove_related": []any{"eee5"}}),
		},
		{"UID", []string{"--parent", fakePeerUID}, editLinkPath, links(map[string]any{"set_parent": fakePeerUID})},
		{"issue in another project", []string{"--blocks", "spoke-project#d4ex"}, editLinkPath, links(map[string]any{"add_blocks": []any{"spoke-project#d4ex"}})},
		{"same parent twice", []string{"--parent", "d4ex", "--parent", "d4ex"}, editLinkPath, links(map[string]any{"set_parent": "d4ex"})},
		{"same parent in two forms", []string{"--parent", "d4ex", "--parent", "example-project#d4ex"}, editLinkPath, links(map[string]any{"set_parent": "d4ex"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			respondEdit(t, d, nil)
			d.Output(append([]string{"--as", "worker", "edit", "abc4"}, tc.args...)...)
			var got map[string]any
			d.Request(http.MethodPatch, tc.path).Decode(t, &got)
			tc.want["actor"] = "worker"
			assert.Equal(t, tc.want, got)
		})
	}
}

// One wrong value must stop the whole edit. The fake daemon fails the test if
// any part of it is sent.
func TestEditRejectsBadValuesBeforeTheRequest(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"empty title", []string{"--title", ""}, "--title must not be empty"},
		{"blank title", []string{"--title", " \t\n"}, "--title must not be empty"},
		{"empty link", []string{"--blocks", ""}, "--blocks must not be empty"},
		{"comma only", []string{"--blocks", ","}, "--blocks must not be empty"},
		{"empty link next to a title", []string{"--title", "NEW", "--blocks", ""}, "--blocks must not be empty"},
		{"two parents", []string{"--parent", "aaa1", "--parent", "bbb2"}, "--parent only accepts one ref"},
		{"two removed parents", []string{"--remove-parent", "aaa1", "--remove-parent", "bbb2"}, "--remove-parent only accepts one ref"},
		{"negative content revision", []string{"--body", "x", "--expected-content-revision", "-1"}, "must be non-negative"},
		{"empty stdin", []string{"--body-stdin"}, `--body ""`},
		{"added and removed, in two forms", []string{"--blocks", "d4ex", "--remove-blocks", fakePeerUID}, "--blocks and --remove-blocks both target"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			peer := fakeIssue("d4ex", "target")
			peer.UID = fakePeerUID
			d.Respond("GET "+fakeIssuePath("d4ex", ""), fakeShow(peer))
			d.Respond("GET "+fakeIssuePath(fakePeerUID, ""), fakeShow(peer))
			_, _, err := clitest.ExecuteRootCaptureWithInput(d.Context(), t, "", append([]string{"edit", "abc4"}, tc.args...)...)
			got := clitest.RequireCLIError(t, err, cli.ExitValidation)
			assert.Equal(t, cli.KindValidation, got.Kind)
			assert.Contains(t, got.Message, tc.want)
		})
	}
}

func TestEditContentPreconditionOldDaemon(t *testing.T) {
	_, _, err := newTwoProjectFakeDaemon(t, withAPIVersion("0.52.0")).Run("edit", "abc4", "--body", "unsafe", "--expected-content-revision", "0")
	require.ErrorContains(t, err, "requires daemon API 0.53.0")
}

// A refused edit must not leave its follow-up comment.
func TestEditReportsARefusal(t *testing.T) {
	for _, tc := range []struct {
		args         []string
		path         string
		status, exit int
		refusal      api.ErrorEnvelope
	}{
		{[]string{"--body", "x", "--expected-content-revision", "0"}, editPath, http.StatusPreconditionFailed, cli.ExitConfirm, fakeErrorHint("revision_conflict", "content revision is 1", "")},
		{[]string{"--remove-parent", "d4ex"}, editLinkPath, http.StatusConflict, cli.ExitConflict, fakeErrorHint("parent_mismatch", "the current parent does not match #d4ex", "read the current parent")},
	} {
		t.Run(tc.refusal.Error.Code, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			d.RespondStatus("PATCH "+tc.path, tc.status, tc.refusal)
			_, _, err := d.Run(append([]string{"edit", "abc4", "--comment", "note"}, tc.args...)...)
			got := clitest.RequireCLIError(t, err, tc.exit)
			assert.Equal(t, tc.refusal.Error, api.ErrorBody{Code: got.Code, Message: got.Message, Hint: got.Hint})
		})
	}
}

func TestEditPostsItsCommentToTheEditedIssue(t *testing.T) {
	d := newBoundFakeDaemon(t)
	respondEdit(t, d, nil)
	// The UID still names the issue if another change moves it in between.
	comments := fakeIssuePath(fakeIssue("abc4", "").UID, "/comments")
	respondComment(t, d, comments, editPath)
	d.Output("edit", "abc4", "--priority", "1", "--comment", "bumping for incident")
	assert.Equal(t, []string{"bumping for incident"}, commentBodies(t, d, comments))
}

func TestEditOutput(t *testing.T) {
	local := api.LinkPeer{ShortID: "d4ex", Project: fakeProjectName, QualifiedID: "example-project#d4ex"}
	foreign := api.LinkPeer{ShortID: "f5gh", Project: "spoke-project", QualifiedID: "spoke-project#f5gh"}
	for _, tc := range []struct {
		name         string
		unchanged    bool
		changes      *api.LinkChanges
		args         []string
		human, agent string
	}{
		{
			"fields and links", false, &api.LinkChanges{BlocksAdded: []api.LinkPeer{local}, RelatedAdded: []api.LinkPeer{foreign}},
			[]string{"--title", "subject", "--owner", "worker", "--blocks", "d4ex", "--related", "spoke-project#f5gh"},
			"abc4 subject [open] links: +blocks d4ex, +related spoke-project#f5gh\n",
			"OK edit abc4 changed=true\nIssue: abc4 subject\nStatus: open\nChanges: title, owner, links\n",
		},
		{
			"a link that was already gone", false, &api.LinkChanges{}, []string{"--title", "subject", "--remove-blocks", "d4ex"},
			"abc4 subject [open]\n",
			"OK edit abc4 changed=true\nIssue: abc4 subject\nStatus: open\nChanges: title\n",
		},
		{
			"nothing changed", true, &api.LinkChanges{}, []string{"--remove-blocks", "d4ex"},
			"abc4 subject [open] (no changes applied)\n",
			"OK edit abc4 changed=false\nIssue: abc4 subject\nStatus: open\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			issue := fakeIssue("abc4", "subject")
			var response api.EditIssueResponse
			response.Body.Issue, response.Body.Changed, response.Body.Changes = issue.Issue, !tc.unchanged, tc.changes
			if !tc.unchanged {
				response.Body.Event = fakeEventWith(t, issue, nil)
			}
			d.Respond("PATCH "+editLinkPath, response)
			args := append([]string{"edit", "abc4"}, tc.args...)
			assert.Equal(t, tc.human, d.Output(args...))
			assert.Equal(t, tc.agent, d.Output(append([]string{"--agent"}, args...)...))
			var got api.EditIssueResponse
			require.NoError(t, json.Unmarshal([]byte(d.Output(append([]string{"--json"}, args...)...)), &got.Body))
			assert.Equal(t, tc.changes, got.Body.Changes)
		})
	}
}

// A link is stored once, so show names it from the side of the shown issue. Only
// an issue in another project needs its project name.
func TestShowNamesLinksFromTheShownIssue(t *testing.T) {
	shown := fakeIssue("abc4", "subject")
	self := api.LinkPeer{UID: shown.UID, ShortID: "abc4", Project: fakeProjectName}
	local := api.LinkPeer{UID: fakePeerUID, ShortID: "d4ex", Project: fakeProjectName}
	foreign := api.LinkPeer{UID: "01HZNQ7VFPK1XGD8R5MABCF5GH", ShortID: "f5gh", Project: "hub-project", QualifiedID: "hub-project#f5gh"}
	d := newBoundFakeDaemon(t)
	d.Respond("GET "+fakeIssuePath("abc4", ""), fakeShow(shown, func(b *api.ShowIssueResponseBody) {
		b.Links = []api.LinkOut{{Type: "blocks", From: self, To: foreign}, {Type: "blocks", From: foreign, To: self}, {Type: "related", From: self, To: local}}
	}))
	var links []string
	for line := range strings.Lines(d.Output("show", "abc4")) {
		if strings.Contains(line, "block") || strings.Contains(line, "related") {
			links = append(links, strings.TrimSpace(line))
		}
	}
	assert.Equal(t, []string{"blocks: hub-project#f5gh", "blocked-by: hub-project#f5gh", "related: d4ex"}, links)
}
