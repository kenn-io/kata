package projectcmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestPluralCount_PluralizesAlias(t *testing.T) {
	assert.Equal(t, "1 alias", pluralCount(1, "alias"))
	assert.Equal(t, "2 aliases", pluralCount(2, "alias"))
}

// TestProjectResolutionHelpersUseDaemonAPI pins the shared resolver seam to
// one already-resolved daemon connection. A regression back to independently
// supplied context/client/baseURL values could route the lookup through a
// different credential or endpoint than the command that consumes it.
func TestProjectResolutionHelpersUseDaemonAPI(t *testing.T) {
	clitest.ResetFlags(t)
	cli.Flags.Project = "spoke-project"

	deletedAt := "2026-08-25T00:00:00Z"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects" && r.URL.Query().Get("include") == "archived,aliases":
			_, _ = w.Write([]byte(`{"projects":[{"id":17,"name":"archived-project","deleted_at":"` + deletedAt + `"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects" && r.URL.Query().Get("include") == "aliases":
			_, _ = w.Write([]byte(`{"projects":[{"id":7,"name":"spoke-project","aliases":[{"id":1,"project_id":7,"alias_identity":"github.com/example/spoke-project","alias_kind":"git"}]},{"id":8,"name":"empty-project","aliases":[]}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/resolve":
			_, _ = w.Write([]byte(`{"project":{"id":7,"name":"spoke-project"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	a := cli.DaemonAPI{Ctx: t.Context(), BaseURL: srv.URL, Client: srv.Client()}

	active, err := cli.ResolveProjectSelector(a, "spoke-project")
	require.NoError(t, err)
	assert.Equal(t, int64(7), active.ID)

	byAlias, err := cli.ResolveProjectSelector(a, "github.com/example/spoke-project")
	require.NoError(t, err)
	assert.Equal(t, int64(7), byAlias.ID)

	archived, err := cli.ResolveProjectSelectorIncludingArchived(a, "archived-project")
	require.NoError(t, err)
	assert.Equal(t, int64(17), archived.ID)

	id, name, err := cli.ResolveProjectIDAndNameWithClient(a, t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, int64(7), id)
	assert.Equal(t, "spoke-project", name)
}

func TestProjectResolutionFallsBackToShowProjectWhenDaemonOmitsAliases(t *testing.T) {
	clitest.ResetFlags(t)
	var showCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects":
			// Simulate a pre-0.77.0 daemon that ignores include=aliases and omits "aliases".
			_, _ = w.Write([]byte(`{"projects":[{"id":7,"name":"legacy-project"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/7":
			showCalls++
			_, _ = w.Write([]byte(`{"aliases":[{"id":3,"project_id":7,"alias_identity":"github.com/example/legacy-project","alias_kind":"git"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	a := cli.DaemonAPI{Ctx: t.Context(), BaseURL: srv.URL, Client: srv.Client()}

	matched, err := cli.ResolveProjectSelector(a, "github.com/example/legacy-project")
	require.NoError(t, err)
	assert.Equal(t, int64(7), matched.ID)
	assert.Equal(t, 1, showCalls)
}

func TestProjects_ListAgentIncludesStats(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	p, err := env.DB.CreateProject(ctx, "kata")
	require.NoError(t, err)
	open, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "open", Author: "tester"})
	require.NoError(t, err)
	_, _, err = env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "closed", Author: "tester"})
	require.NoError(t, err)
	_, _, _, err = env.DB.CloseIssue(ctx, open.ID, "done", "tester", "", nil)
	require.NoError(t, err)

	out := realdaemon.RequireCmdOutput(t, env, "--agent", "projects", "list")

	assert.Equal(t, "OK projects count=1\n- project=kata id="+clitest.Itoa(p.ID)+" open=1 closed=1\n", out)
}

func TestProjectsCreateCreatesProjectWithoutWorkspaceBinding(t *testing.T) {
	env := testenv.New(t)
	dir := t.TempDir()

	out := realdaemon.RequireCmdOutput(t, env, "--workspace", dir, "projects", "create", "example-project")

	assert.Contains(t, out, "created project #")
	assert.Contains(t, out, "(example-project)")
	assert.NoFileExists(t, filepath.Join(dir, ".kata.toml"))
	assert.NoFileExists(t, filepath.Join(dir, ".gitignore"))
	got, err := env.DB.ProjectByName(t.Context(), "example-project")
	require.NoError(t, err)
	assert.Equal(t, "example-project", got.Name)
}

func TestProjectsCreateExistingProjectIsIdempotent(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	p, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)

	out := realdaemon.RequireCmdOutput(t, env, "projects", "create", "example-project")

	assert.Equal(t, "project #"+clitest.Itoa(p.ID)+" (example-project) already exists\n", out)
}

func TestProjectsCreateJSONFlagsReturnDaemonResponse(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "--json", args: []string{"--json", "projects", "create", "example-project"}},
		{name: "--format json", args: []string{"--format", "json", "projects", "create", "example-project"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testenv.New(t)
			out := realdaemon.RequireCmdOutput(t, env, tc.args...)

			var got struct {
				Project struct {
					ID   int64  `json:"id"`
					Name string `json:"name"`
				} `json:"project"`
				Created bool `json:"created"`
			}
			require.NoError(t, json.Unmarshal([]byte(out), &got))
			assert.NotZero(t, got.Project.ID)
			assert.Equal(t, "example-project", got.Project.Name)
			assert.True(t, got.Created)
		})
	}
}

func TestProjectsCreateAgentOutput(t *testing.T) {
	env := testenv.New(t)

	out := realdaemon.RequireCmdOutput(t, env, "--agent", "projects", "create", "example-project")

	got, err := env.DB.ProjectByName(t.Context(), "example-project")
	require.NoError(t, err)
	assert.Equal(t, "OK project action=create id="+clitest.Itoa(got.ID)+" project=example-project created=true\n", out)
}

func TestProjectsCreateRejectsWhitespaceNameBeforeRequest(t *testing.T) {
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		http.Error(w, "unexpected request", http.StatusTeapot)
	}))
	t.Cleanup(srv.Close)

	_, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), srv.URL),
		"projects", "create", "   ")

	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, ce.Message, "project name must be non-empty")
	assert.Equal(t, 0, requests)
}

func TestProjectsCreatePreservesArchivedNameConflict(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	p, err := env.DB.CreateProject(ctx, "review notes")
	require.NoError(t, err)
	_, err = env.DB.CreateProject(ctx, "org/review notes")
	require.NoError(t, err)
	_, _, err = env.DB.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: p.ID, Actor: "tester"})
	require.NoError(t, err)

	_, err = realdaemon.RunCmdOutput(t, env, "projects", "create", "review notes")

	ce := clitest.RequireCLIError(t, err, cli.ExitConflict)
	assert.Equal(t, "project_archived", ce.Code)
	assert.Contains(t, ce.Message, "archived")
	assert.Contains(t, ce.Hint, "kata projects restore id:"+clitest.Itoa(p.ID))
}

func TestProjectsShowArchivedProjectCarriesRestoreHint(t *testing.T) {
	env := testenv.New(t)
	p, err := env.DB.CreateProject(t.Context(), "retired project")
	require.NoError(t, err)
	_, _, err = env.DB.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: p.ID, Actor: "tester"})
	require.NoError(t, err)

	for _, selector := range []string{clitest.Itoa(p.ID), "retired project", "id:" + clitest.Itoa(p.ID)} {
		_, err = realdaemon.RunCmdOutput(t, env, "projects", "show", selector)

		ce := clitest.RequireCLIError(t, err, cli.ExitNotFound)
		assert.Equal(t, "project_not_found", ce.Code, selector)
		assert.Contains(t, ce.Hint, "kata projects restore id:"+clitest.Itoa(p.ID), selector)
	}
}

func TestProjectsShowActiveSuffixMatchIgnoresArchivedProjects(t *testing.T) {
	env := testenv.New(t)
	active, err := env.DB.CreateProject(t.Context(), "team/docs")
	require.NoError(t, err)
	archived, err := env.DB.CreateProject(t.Context(), "old/docs")
	require.NoError(t, err)
	_, _, err = env.DB.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: archived.ID, Actor: "tester"})
	require.NoError(t, err)

	out, err := realdaemon.RunCmdOutput(t, env, "projects", "show", "docs", "--json")

	require.NoError(t, err)
	assert.Contains(t, out, `"name":"team/docs"`)
	assert.Contains(t, out, `"id":`+clitest.Itoa(active.ID))
}

func TestProjects_ShowAgentUsesReadShape(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	p, err := env.DB.CreateProject(ctx, "kata")
	require.NoError(t, err)
	closed, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "closed", Author: "tester"})
	require.NoError(t, err)
	_, _, err = env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "open", Author: "tester"})
	require.NoError(t, err)
	_, _, _, err = env.DB.CloseIssue(ctx, closed.ID, "done", "tester", "", nil)
	require.NoError(t, err)

	out := realdaemon.RequireCmdOutput(t, env, "--agent", "projects", "show", clitest.Itoa(p.ID))

	assert.Equal(t, "OK projects count=1\n- project=kata id="+clitest.Itoa(p.ID)+"\n", out)
}

func TestProjects_ShowAgentDoesNotFetchStats(t *testing.T) {
	var statsRequests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/projects" && r.URL.Query().Get("include") == "stats":
			statsRequests++
			http.Error(w, "unexpected stats request", http.StatusTeapot)
		case r.URL.Path == "/api/v1/projects":
			_, _ = w.Write([]byte(`{"projects":[{"id":1,"name":"kata"}]}`))
		case r.URL.Path == "/api/v1/projects/1":
			_, _ = w.Write([]byte(`{"project":{"id":1,"name":"kata"},"aliases":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	clitest.ResetFlags(t)
	stdout, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), srv.URL),
		"--agent", "projects", "show", "kata")
	require.NoError(t, err)

	assert.Equal(t, "OK projects count=1\n- project=kata id=1\n", stdout)
	assert.Equal(t, 0, statsRequests)
}

func TestProjectsNumericCollision(t *testing.T) {
	for _, archived := range []string{"neither", "name"} {
		t.Run(archived, func(t *testing.T) {
			env := testenv.New(t)
			ctx := t.Context()
			orchard, err := env.DB.CreateProject(ctx, "orchard")
			require.NoError(t, err)
			n := clitest.Itoa(orchard.ID)
			numeric, err := env.DB.CreateProject(ctx, n)
			require.NoError(t, err)
			check := func(args ...string) {
				t.Helper()
				_, err := realdaemon.RunCmdOutput(t, env, args...)
				e := clitest.RequireCLIError(t, err, cli.ExitValidation)
				assert.Contains(t, e.Message, "#"+n+" orchard")
				assert.Contains(t, e.Message, "#"+clitest.Itoa(numeric.ID)+" "+n)
				assert.Contains(t, e.Message, "pass id:<ID> or name:<name>")
			}
			if archived == "name" {
				_, _, err = env.DB.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: numeric.ID, Actor: "tester"})
				require.NoError(t, err)
			}
			check("projects", "rename", n, "garden")
			check("projects", "show", n)
			if archived != "neither" {
				return
			}
			for _, project := range []db.Project{orchard, numeric} {
				got, err := env.DB.ProjectByID(ctx, project.ID)
				require.NoError(t, err)
				assert.Equal(t, project.Name, got.Name)
			}
			realdaemon.RequireCmdOutput(t, env, "projects", "rename", "id:"+n, "garden")
			realdaemon.RequireCmdOutput(t, env, "projects", "rename", "name:"+n, "grove")
			garden, err := env.DB.ProjectByName(ctx, "garden")
			require.NoError(t, err)
			assert.Equal(t, orchard.ID, garden.ID)
			grove, err := env.DB.ProjectByName(ctx, "grove")
			require.NoError(t, err)
			assert.Equal(t, numeric.ID, grove.ID)
		})
	}
}

func TestProjectsLiteralPrefixes(t *testing.T) {
	projects := []cli.ProjectRef{
		{ID: 1, Name: "x"},
		{ID: 2, Name: "id:1"},
		{ID: 3, Name: "name:x"},
		{ID: 4, Name: "999999", Aliases: []cli.ProjectAliasRef{{AliasIdentity: "github.com/example/123"}}},
		{ID: 5, Name: "id:999999"},
	}
	for _, tc := range []struct {
		selector string
		want     *cli.ProjectRef
	}{
		{"id:1", &projects[0]},
		{"name:x", &projects[0]},
		{"id:2", &projects[1]},
		{"id:999999", nil},
		{"name:id:1", &projects[1]},
		{"name:name:x", &projects[2]},
		{"999999", &projects[3]},
		{"123", nil},
	} {
		got, err := cli.ResolveProjectSelectorFromRefs(tc.selector, projects)
		if tc.want == nil {
			_ = clitest.RequireCLIError(t, err, cli.ExitNotFound)
			continue
		}
		require.NoError(t, err, tc.selector)
		assert.Equal(t, *tc.want, got, tc.selector)
	}
}

func TestProjects_RestoreArchivedProjectByName(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	p, err := env.DB.CreateProject(ctx, "retry-import")
	require.NoError(t, err)
	_, err = env.DB.AttachAlias(ctx, p.ID, "github.com/wesm/retry-import", "git")
	require.NoError(t, err)
	_, _, err = env.DB.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: p.ID, Actor: "tester"})
	require.NoError(t, err)

	out := realdaemon.RequireCmdOutput(t, env, "projects", "restore", "retry-import")
	assert.Contains(t, out, "restored project #"+clitest.Itoa(p.ID)+" (retry-import)")
	assert.Contains(t, out, "run 'kata init' in the workspace to reattach an alias")

	got, err := env.DB.ProjectByName(ctx, "retry-import")
	require.NoError(t, err)
	assert.Equal(t, p.ID, got.ID)
	assert.Nil(t, got.DeletedAt)
}

func TestProjects_RenameAgentOutput(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	p, err := env.DB.CreateProject(ctx, "old")
	require.NoError(t, err)

	out := realdaemon.RequireCmdOutput(t, env, "--agent", "projects", "rename", clitest.Itoa(p.ID), "new name")

	assert.Equal(t, "OK project action=rename id="+clitest.Itoa(p.ID)+" project=\"new name\"\n", out)
}

func TestProjects_RestoreActiveProjectIsNoop(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	p, err := env.DB.CreateProject(ctx, "active")
	require.NoError(t, err)

	out := realdaemon.RequireCmdOutput(t, env, "projects", "restore", "active")
	assert.Contains(t, out, "project #"+clitest.Itoa(p.ID)+" (active) is already active")
}

func TestProjectsRewriteAuthorCLIReportsCounts(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	ctx := t.Context()
	from, to := "old-agent", "new-agent"
	owner := from
	subject, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: pid,
		Title:     "rewrite subject",
		Author:    from,
		Owner:     &owner,
	})
	require.NoError(t, err)
	peer, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: pid,
		Title:     "rewrite peer",
		Author:    "peer-agent",
	})
	require.NoError(t, err)
	_, _, err = env.DB.CreateComment(ctx, db.CreateCommentParams{
		IssueID: subject.ID,
		Author:  from,
		Body:    "rewrite comment",
	})
	require.NoError(t, err)
	_, err = env.DB.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: subject.ID,
		ToIssueID:   peer.ID,
		Type:        "blocks",
		Author:      from,
	})
	require.NoError(t, err)

	out := realdaemon.RunCLI(t, env, dir, "projects", "rewrite-author",
		"--from", from, "--to", to)

	assert.Contains(t, out, "author identity rewritten")
	assert.Contains(t, out, "issue authors: 1")
	assert.Contains(t, out, "issue owners: 1")
	assert.Contains(t, out, "comment authors: 1")
	assert.Contains(t, out, "link authors: 1")
	updated, err := env.DB.IssueByID(ctx, subject.ID)
	require.NoError(t, err)
	assert.Equal(t, to, updated.Author)
}

func TestProjectsRewriteAuthorCLIJSONCounts(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	ctx := t.Context()
	from, to := "old-agent", "new-agent"
	_, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: pid,
		Title:     "rewrite subject",
		Author:    from,
	})
	require.NoError(t, err)

	out := realdaemon.RunCLI(t, env, dir, "--json", "projects", "rewrite-author",
		"--from", from, "--to", to)

	var got struct {
		Changed        bool  `json:"changed"`
		IssueAuthors   int64 `json:"issue_authors"`
		IssueOwners    int64 `json:"issue_owners"`
		CommentAuthors int64 `json:"comment_authors"`
		LinkAuthors    int64 `json:"link_authors"`
		Total          int64 `json:"total"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.True(t, got.Changed)
	assert.Equal(t, int64(1), got.IssueAuthors)
	assert.Equal(t, int64(0), got.IssueOwners)
	assert.Equal(t, int64(0), got.CommentAuthors)
	assert.Equal(t, int64(0), got.LinkAuthors)
	assert.Equal(t, int64(1), got.Total)
}

func TestProjectsRewriteAuthorCLIRejectsEmptyTo(t *testing.T) {
	env, dir, _ := realdaemon.SetupCLIWorkspace(t)

	_, err := realdaemon.RunCLICapture(t, env, dir, "projects", "rewrite-author",
		"--from", "old-agent", "--to", "   ")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "--to is required")
}

// TestProjects_MergeReportsShortIDExtensions exercises the auto-extension
// reporting path on `kata projects merge`. The two issues share the
// length-4 short_id `d4ex`, so the merge extends the source-side row to
// length 5 (`xd4ex`) before moving it onto the target.
func TestProjects_MergeReportsShortIDExtensions(t *testing.T) {
	const (
		// last 4 = D4EX, last 5 = XD4EX → extends to xd4ex.
		srcUID = "01HZNQ7VFPK1XGD8R5MABXD4EX"
		// last 4 = D4EX, last 5 = CD4EX → stays as d4ex on the target.
		dstUID = "01HZNQ7VFPK1XGD8R5MABCD4EX"
	)
	env := testenv.New(t)
	ctx := t.Context()
	src, err := env.DB.CreateProject(ctx, "src")
	require.NoError(t, err)
	dst, err := env.DB.CreateProject(ctx, "dst")
	require.NoError(t, err)
	_, _, err = env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: src.ID, Title: "from src", Author: "tester", UID: srcUID,
	})
	require.NoError(t, err)
	_, _, err = env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: dst.ID, Title: "from dst", Author: "tester", UID: dstUID,
	})
	require.NoError(t, err)

	out, err := realdaemon.RunCmdOutput(t, env, "--json", "projects", "merge", clitest.Itoa(src.ID), clitest.Itoa(dst.ID))
	require.NoError(t, err)

	var got struct {
		ShortIDExtensions []map[string]string `json:"short_id_extensions"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Len(t, got.ShortIDExtensions, 1)
	assert.Equal(t, "d4ex", got.ShortIDExtensions[0]["pre_merge_short_id"])
	assert.Equal(t, "xd4ex", got.ShortIDExtensions[0]["post_merge_short_id"])
	assert.Equal(t, srcUID, got.ShortIDExtensions[0]["uid"])
}

func TestProjects_PurgeArchivedFreesName(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	p, err := env.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	_, _, err = env.DB.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: p.ID, Actor: "tester"})
	require.NoError(t, err)

	out := realdaemon.RequireCmdOutput(t, env, "projects", "purge", "spoke-project",
		"--force", "--confirm", "PURGE spoke-project")
	assert.Contains(t, out, "purged")
	assert.Contains(t, out, "name is now free")

	_, err = env.DB.ProjectByID(ctx, p.ID)
	require.ErrorIs(t, err, db.ErrNotFound)
}

func TestProjects_PurgeRequiresForce(t *testing.T) {
	env := testenv.New(t)
	// No project created: the --force gate must fire before any daemon lookup,
	// so the error is the validation error, not a not-found.
	_, err := realdaemon.RunCmdOutput(t, env, "projects", "purge", "spoke-project")
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, ce.Message, "--force")
}

func TestProjects_PurgeNoConfirmNonTTYFails(t *testing.T) {
	env := testenv.New(t)
	// Force non-TTY so ResolveConfirm rejects with confirm_required instead of
	// prompting; otherwise a TTY stdin would yield confirm_mismatch.
	clitest.StubIsTTY(t, false)
	ctx := t.Context()
	p, err := env.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	_, _, err = env.DB.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: p.ID, Actor: "tester"})
	require.NoError(t, err)
	_, err = realdaemon.RunCmdOutput(t, env, "projects", "purge", "spoke-project", "--force")
	ce := clitest.RequireCLIError(t, err, cli.ExitConfirm)
	assert.Equal(t, "confirm_required", ce.Code)
}

// TestProjects_MergeHumanOutputReportsExtensions covers the non-JSON path: the
// merged-project summary line drops the legacy `next #N` clause and gains a
// per-extension `extended <project>#<short> from <pre> to <post>` line.
func TestProjects_MergeHumanOutputReportsExtensions(t *testing.T) {
	const (
		srcUID = "01HZNQ7VFPK1XGD8R5MABXD4EX"
		dstUID = "01HZNQ7VFPK1XGD8R5MABCD4EX"
	)
	env := testenv.New(t)
	ctx := t.Context()
	src, err := env.DB.CreateProject(ctx, "src")
	require.NoError(t, err)
	dst, err := env.DB.CreateProject(ctx, "dst")
	require.NoError(t, err)
	_, _, err = env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: src.ID, Title: "from src", Author: "tester", UID: srcUID,
	})
	require.NoError(t, err)
	_, _, err = env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: dst.ID, Title: "from dst", Author: "tester", UID: dstUID,
	})
	require.NoError(t, err)

	out := realdaemon.RequireCmdOutput(t, env, "projects", "merge", clitest.Itoa(src.ID), clitest.Itoa(dst.ID))
	assert.NotContains(t, out, "next #")
	assert.Contains(t, out, "extended dst#xd4ex from d4ex to xd4ex")
}

func TestProjectsMergeAllowsLongRunningRequest(t *testing.T) {
	t.Setenv("KATA_HTTP_TIMEOUT", "100ms")
	synctest.Test(t, func(t *testing.T) {
		clitest.ResetFlags(t)
		d := clitest.NewFakeDaemon(t)
		d.Handle("GET /api/v1/projects", func(w http.ResponseWriter, _ *http.Request) {
			clitest.WriteJSON(w, http.StatusOK, map[string]any{
				"projects": []map[string]any{
					{"id": 1, "uid": "01HZNQ7VFPK1XGD8R5MABCD4SR", "name": "source-project", "aliases": []any{}},
					{"id": 2, "uid": "01HZNQ7VFPK1XGD8R5MABCD4TG", "name": "target-project", "aliases": []any{}},
				},
			})
		})
		d.Handle("POST /api/v1/projects/2/merge", func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(300 * time.Millisecond)
			clitest.WriteJSON(w, http.StatusOK, map[string]any{
				"source":        map[string]any{"id": 1, "uid": "01HZNQ7VFPK1XGD8R5MABCD4SR", "name": "source-project"},
				"target":        map[string]any{"id": 2, "uid": "01HZNQ7VFPK1XGD8R5MABCD4TG", "name": "target-project"},
				"issues_moved":  100,
				"aliases_moved": 0,
				"events_moved":  200,
			})
		})

		out := d.Output("--as", "worker", "projects", "merge", "source-project", "target-project")
		assert.Contains(t, out, "merged project #1 into #2 (target-project); moved 100 issues, 0 aliases, 200 events")
	})
}

func TestProjectsPurgeAllowsLongRunningRequest(t *testing.T) {
	t.Setenv("KATA_HTTP_TIMEOUT", "100ms")
	synctest.Test(t, func(t *testing.T) {
		clitest.ResetFlags(t)
		d := clitest.NewFakeDaemon(t)
		d.Handle("GET /api/v1/projects", func(w http.ResponseWriter, _ *http.Request) {
			clitest.WriteJSON(w, http.StatusOK, map[string]any{
				"projects": []map[string]any{
					{"id": 1, "uid": "01HZNQ7VFPK1XGD8R5MABCD4OL", "name": "old-project", "deleted_at": "2026-08-25T00:00:00Z", "aliases": []any{}},
				},
			})
		})
		d.Handle("POST /api/v1/projects/1/actions/purge", func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(300 * time.Millisecond)
			clitest.WriteJSON(w, http.StatusOK, map[string]any{
				"purge_log": map[string]any{"id": 1, "project_name": "old-project"},
			})
		})

		out := d.Output("--as", "worker", "projects", "purge", "old-project", "--force", "--confirm", "PURGE old-project")
		assert.Contains(t, out, "old-project purged (irreversible); name is now free")
	})
}
