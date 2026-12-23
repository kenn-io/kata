package commands

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

const offerOrigin = "https://github.com/example-org/spoke-project.git"

const closeReason = "superseded by the rewritten login flow tracked in another task now"

// offerEnv is a daemon plus an unlinked git checkout of offerOrigin.
func offerEnv(t *testing.T, opts ...testenv.Option) (*testenv.Env, string) {
	t.Helper()
	clitest.SetupKataEnv(t)
	t.Setenv("KATA_SERVER", "")
	t.Setenv("KATA_AUTHOR", "tester")
	clitest.ResetFlags(t)
	env := testenv.New(t, opts...)
	dir := t.TempDir()
	clitest.RunGit(t, dir, "init", "--quiet")
	clitest.RunGit(t, dir, "remote", "add", "origin", offerOrigin)
	return env, dir
}

// registeredCheckout registers spoke-project with this checkout's alias and
// one issue, leaving the folder without .kata.toml.
func registeredCheckout(t *testing.T, env *testenv.Env, dir string) (db.Project, db.Issue) {
	t.Helper()
	project := aliasedProject(t, env, dir)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "existing task", Author: "tester"})
	require.NoError(t, err)
	return project, issue
}

// aliasedProject creates spoke-project with this checkout's alias attached.
func aliasedProject(t *testing.T, env *testenv.Env, dir string) db.Project {
	t.Helper()
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	_, err = env.DB.AttachAlias(t.Context(), project.ID, checkoutAlias(t, dir), "git")
	require.NoError(t, err)
	return project
}

// archivedCheckout archives the project this checkout's alias belongs to.
func archivedCheckout(args ...string) func(*testing.T, *testenv.Env, string) []string {
	return func(t *testing.T, env *testenv.Env, dir string) []string {
		project := aliasedProject(t, env, dir)
		_, err := clitest.RunCmdOutput(t, env, "projects", "remove", project.Name)
		require.NoError(t, err)
		return args
	}
}

func checkoutAlias(t *testing.T, dir string) string {
	t.Helper()
	disc, err := config.DiscoverPaths(dir)
	require.NoError(t, err)
	info, err := config.ComputeAliasIdentity(t.Context(), disc)
	require.NoError(t, err)
	return info.Identity
}

// runAtTerminal runs kata in dir as a person at a terminal typing input.
func runAtTerminal(t *testing.T, env *testenv.Env, dir, input string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	clitest.StubIsTTY(t, true)
	return runTyped(t, env, dir, input, args...)
}

// runTyped runs kata in dir with input on a file stdin; callers set IsTTY.
func runTyped(t *testing.T, env *testenv.Env, dir, input string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	stdinPath := filepath.Join(t.TempDir(), "stdin")
	require.NoError(t, os.WriteFile(stdinPath, []byte(input), 0o600))
	stdin, err := os.Open(stdinPath) //nolint:gosec // test-controlled path
	require.NoError(t, err)
	defer func() { _ = stdin.Close() }()
	return runWithStdin(t, env, dir, stdin, args...)
}

func runWithStdin(t *testing.T, env *testenv.Env, dir string, stdin *os.File, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	clitest.ResetFlags(t)
	stdoutPath := filepath.Join(t.TempDir(), "stdout")
	out, err := os.Create(stdoutPath) //nolint:gosec // test-controlled path
	require.NoError(t, err)
	defer func() { _ = out.Close() }()
	stderrPath := filepath.Join(t.TempDir(), "stderr")
	errFile, err := os.Create(stderrPath) //nolint:gosec // test-controlled path
	require.NoError(t, err)
	defer func() { _ = errFile.Close() }()
	cmd := clitest.NewRootCmd()
	cmd.SetIn(stdin)
	cmd.SetOut(out)
	cmd.SetErr(errFile)
	cmd.SetArgs(append([]string{"--workspace", dir}, args...))
	ctx := t.Context()
	if env != nil {
		ctx = clitest.ContextWithBaseURL(ctx, env.URL)
	}
	cmd.SetContext(ctx)
	runErr := cmd.Execute()
	bs, readErr := os.ReadFile(stdoutPath) //nolint:gosec // test-controlled path
	require.NoError(t, readErr)
	es, readErr := os.ReadFile(stderrPath) //nolint:gosec // test-controlled path
	require.NoError(t, readErr)
	return string(bs), string(es), runErr
}

// runAtPTY runs kata with a pseudo-terminal stdin that receives typed, as a
// person typing a body, Ctrl-D, and then the answer.
func runAtPTY(t *testing.T, env *testenv.Env, dir, typed string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("pseudo-terminals are POSIX-only")
	}
	clitest.StubIsTTY(t, true)
	master, tty, err := pty.Open()
	require.NoError(t, err)
	defer func() { _ = master.Close(); _ = tty.Close() }()
	_, err = master.WriteString(typed)
	require.NoError(t, err)
	return runWithStdin(t, env, dir, tty, args...)
}

func boundName(t *testing.T, dir string) string {
	t.Helper()
	cfg, err := config.ReadProjectConfig(dir)
	require.NoError(t, err)
	return cfg.Project.Name
}

func issueByTitle(t *testing.T, env *testenv.Env, projectName, title string) db.Issue {
	t.Helper()
	project, err := env.DB.ProjectByName(t.Context(), projectName)
	require.NoError(t, err)
	issues, err := env.DB.ListIssues(t.Context(), db.ListIssuesParams{ProjectID: project.ID})
	require.NoError(t, err)
	for _, issue := range issues {
		if issue.Title == title {
			return issue
		}
	}
	t.Fatalf("no issue titled %q in %s", title, projectName)
	return db.Issue{}
}

func offeredCreate(t *testing.T, origin string) {
	t.Helper()
	env, dir := offerEnv(t)
	clitest.RunGit(t, dir, "remote", "set-url", "origin", origin)
	name := strings.TrimSuffix(path.Base(origin), ".git")

	stdout, stderr, err := runAtTerminal(t, env, dir, "y\n", "--as", "reviewer", "create", "fix login", "--idempotency-key", "offer-key")

	require.NoError(t, err, stderr)
	assert.Contains(t, stderr, cli.InitOfferPrompt)
	assert.NotContains(t, stdout, cli.InitOfferPrompt)
	assert.Equal(t, name, boundName(t, dir))
	issueByTitle(t, env, name, "fix login")
	var events struct {
		Events []struct {
			Type  string `json:"type"`
			Actor string `json:"actor"`
		} `json:"events"`
	}
	require.NoError(t, json.Unmarshal([]byte(clitest.RunCLI(t, env, dir, "events", "--json")), &events))
	var creators []string
	for _, event := range events.Events {
		if event.Type == "project.created" {
			creators = append(creators, event.Actor)
		}
	}
	assert.Equal(t, []string{"reviewer"}, creators)

	// Rerunning with the same key reuses the issue.
	clitest.RunCLI(t, env, dir, "create", "fix login", "--idempotency-key", "offer-key")
	project, err := env.DB.ProjectByName(t.Context(), name)
	require.NoError(t, err)
	issues, err := env.DB.ListIssues(t.Context(), db.ListIssuesParams{ProjectID: project.ID})
	require.NoError(t, err)
	assert.Len(t, issues, 1)
}

func TestInitOfferCreateLinksUnlinkedRepoAndCreatesTask(t *testing.T) {
	// A repository whose own name contains "archived" is still just unregistered.
	for _, origin := range []string{offerOrigin, "https://github.com/example-org/archived-documents.git"} {
		t.Run(origin, func(t *testing.T) {
			offeredCreate(t, origin)
		})
	}
}

func TestInitOfferDeclineKeepsTodaysError(t *testing.T) {
	env, dir := offerEnv(t)
	clitest.StubIsTTY(t, false)
	_, _, want := clitest.RunCLIWithErr(t, env, dir, "create", "fix login")
	wantErr := clitest.RequireCLIError(t, want, cli.ExitNotFound)

	_, stderr, err := runAtTerminal(t, env, dir, "n\n", "create", "fix login")

	got := clitest.RequireCLIError(t, err, wantErr.ExitCode)
	assert.Equal(t, wantErr.Message, got.Message)
	assert.Contains(t, stderr, cli.InitOfferPrompt)
	assert.NoFileExists(t, filepath.Join(dir, config.ProjectConfigFilename))
	_, err = env.DB.ProjectByName(t.Context(), "spoke-project")
	require.ErrorIs(t, err, db.ErrNotFound)
}

func TestInitOfferTypedBodyIsKeptExactly(t *testing.T) {
	const body = "typed body\nsecond line"
	typed := body + "\n\x04y\n"
	t.Run("create", func(t *testing.T) {
		env, dir := offerEnv(t)

		_, stderr, err := runAtPTY(t, env, dir, typed, "create", "fix login", "--body-stdin")

		require.NoError(t, err, stderr)
		assert.Equal(t, body, issueByTitle(t, env, "spoke-project", "fix login").Body)
	})
	t.Run("create with link", func(t *testing.T) {
		env, dir := offerEnv(t)
		other, err := env.DB.CreateProject(t.Context(), "other-project")
		require.NoError(t, err)
		target, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: other.ID, Title: "target", Author: "tester"})
		require.NoError(t, err)

		_, stderr, err := runAtPTY(t, env, dir, typed, "create", "fix login", "--body-stdin", "--related", "other-project#"+target.ShortID)

		require.NoError(t, err, stderr)
		assert.Contains(t, stderr, cli.InitOfferPrompt)
		assert.Equal(t, body, issueByTitle(t, env, "spoke-project", "fix login").Body)
	})
	t.Run("comment", func(t *testing.T) {
		env, dir := offerEnv(t)
		_, issue := registeredCheckout(t, env, dir)

		_, stderr, err := runAtPTY(t, env, dir, typed, "comment", issue.ShortID, "--body-stdin")

		require.NoError(t, err, stderr)
		assert.Contains(t, stderr, cli.InitOfferPrompt)
		comments, err := env.DB.CommentsByIssue(t.Context(), issue.ID)
		require.NoError(t, err)
		require.Len(t, comments, 1)
		assert.Equal(t, body, comments[0].Body)
	})
	t.Run("comment edit", func(t *testing.T) {
		env, dir := offerEnv(t)
		_, issue := registeredCheckout(t, env, dir)
		comment, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: "draft"})
		require.NoError(t, err)

		_, stderr, err := runAtPTY(t, env, dir, typed, "comment", "edit", issue.ShortID, comment.UID, "--body-stdin")

		require.NoError(t, err, stderr)
		assert.Contains(t, stderr, cli.InitOfferPrompt)
		comments, err := env.DB.CommentsByIssue(t.Context(), issue.ID)
		require.NoError(t, err)
		require.Len(t, comments, 1)
		assert.Equal(t, body, comments[0].Body)
	})
	t.Run("edit", func(t *testing.T) {
		env, dir := offerEnv(t)
		_, issue := registeredCheckout(t, env, dir)

		_, stderr, err := runAtPTY(t, env, dir, typed, "edit", issue.ShortID, "--body-stdin")

		require.NoError(t, err, stderr)
		assert.Contains(t, stderr, cli.InitOfferPrompt)
		edited, err := env.DB.IssueByID(t.Context(), issue.ID)
		require.NoError(t, err)
		assert.Equal(t, body, edited.Body)
	})
}

func TestInitOfferBatchMoveAsksOnce(t *testing.T) {
	for _, answer := range []string{"y", "n"} {
		t.Run(answer, func(t *testing.T) {
			env, dir := offerEnv(t)
			// The project exists but this checkout's alias isn't attached.
			project, err := env.DB.CreateProject(t.Context(), "spoke-project")
			require.NoError(t, err)
			target, err := env.DB.CreateProject(t.Context(), "target-project")
			require.NoError(t, err)
			bare, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "bare", Author: "tester"})
			require.NoError(t, err)
			qualified, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "qualified", Author: "tester"})
			require.NoError(t, err)

			_, stderr, _ := runAtTerminal(t, env, dir, answer+"\n", "move", bare.ShortID, "spoke-project#"+qualified.ShortID, target.Name)

			assert.Equal(t, 1, strings.Count(stderr, cli.InitOfferPrompt))
			movedBare, err := env.DB.IssueByID(t.Context(), bare.ID)
			require.NoError(t, err)
			movedQualified, err := env.DB.IssueByID(t.Context(), qualified.ID)
			require.NoError(t, err)
			assert.Equal(t, target.ID, movedQualified.ProjectID)
			if answer == "y" {
				assert.Equal(t, target.ID, movedBare.ProjectID)
			} else {
				assert.Equal(t, project.ID, movedBare.ProjectID)
			}
		})
	}
}

func TestInitOfferSendDoesNotAskAfterTransportFailure(t *testing.T) {
	_, dir := offerEnv(t)
	clitest.StubIsTTY(t, true)
	stdin, err := os.Open(os.DevNull)
	require.NoError(t, err)
	defer func() { _ = stdin.Close() }()
	stderrPath := filepath.Join(t.TempDir(), "stderr")
	stderr, err := os.Create(stderrPath) //nolint:gosec // test-controlled path
	require.NoError(t, err)
	defer func() { _ = stderr.Close() }()
	cmd := &cobra.Command{}
	cmd.SetIn(stdin)
	cmd.SetOut(os.Stdout)
	cmd.SetErr(stderr)
	cmd.SetContext(t.Context())
	calls := 0
	p := &cli.ProjectMutation{Cmd: cmd, Start: dir}

	_, err = p.Send(func() (*http.Response, []byte, error) {
		calls++
		return nil, nil, &cli.Error{Message: "connection refused", Kind: cli.KindDaemonUnavail, ExitCode: cli.ExitDaemonUnavail}
	})

	require.Error(t, err)
	assert.Equal(t, 1, calls)
	got, readErr := os.ReadFile(stderrPath) //nolint:gosec // test-controlled path
	require.NoError(t, readErr)
	assert.Empty(t, got)
}

func TestInitOfferOtherLookups(t *testing.T) {
	t.Run("close", func(t *testing.T) {
		env, dir := offerEnv(t)
		_, issue := registeredCheckout(t, env, dir)

		_, stderr, err := runAtTerminal(t, env, dir, "y\n", "close", issue.ShortID, "--wontfix",
			"-m", "superseded by the rewritten login flow tracked in another task now")

		require.NoError(t, err, stderr)
		assert.Contains(t, stderr, cli.InitOfferPrompt)
		closed, err := env.DB.IssueByID(t.Context(), issue.ID)
		require.NoError(t, err)
		assert.Equal(t, "closed", closed.Status)
	})
	t.Run("sync github enable", func(t *testing.T) {
		f := newGitHubSyncCLIFixture(t)
		dir := t.TempDir()
		clitest.RunGit(t, dir, "init", "--quiet")
		clitest.RunGit(t, dir, "remote", "add", "origin", offerOrigin)

		_, stderr, err := runAtTerminal(t, f.env, dir, "y\n", "sync", "github", "enable", "--repo", "example-owner/example-repo")

		require.NoError(t, err, stderr)
		assert.Contains(t, stderr, cli.InitOfferPrompt)
		// The fixture's spoke-project belongs to another remote.
		project, err := f.env.DB.ProjectByName(t.Context(), "example-org-spoke-project")
		require.NoError(t, err)
		binding, err := f.env.DB.IssueSyncBindingByProject(t.Context(), project.ID)
		require.NoError(t, err)
		assert.True(t, binding.Enabled)
	})
	t.Run("cron job create", func(t *testing.T) {
		env, dir := offerEnv(t)
		file := filepath.Join(t.TempDir(), "job.json")
		require.NoError(t, os.WriteFile(file, []byte(`{"name":"Inspect","definition":{"version":1,"kind":"job","enabled":false,"trigger":{"kind":"interval","interval_seconds":7200},"action":{"kind":"execute","prompt":"Inspect"},"issue":{"kind":"per-run","title":"Inspection"},"overlap":"forbid","catchup":"all"}}`), 0o600))

		stdout, stderr, err := runAtTerminal(t, env, dir, "y\n", "cron", "job", "create", "--file", file)

		require.NoError(t, err, stderr)
		assert.Contains(t, stderr, cli.InitOfferPrompt)
		var response map[string]any
		require.NoError(t, json.Unmarshal([]byte(stdout), &response), stdout)
	})
	t.Run("federation enable", func(t *testing.T) {
		env, dir := offerEnv(t)

		_, stderr, err := runAtTerminal(t, env, dir, "y\n", "federation", "enable")

		require.NoError(t, err, stderr)
		assert.Contains(t, stderr, cli.InitOfferPrompt)
		project, err := env.DB.ProjectByName(t.Context(), "spoke-project")
		require.NoError(t, err)
		binding, err := env.DB.FederationBindingByProject(t.Context(), project.ID)
		require.NoError(t, err)
		assert.Equal(t, db.FederationRoleHub, binding.Role)
	})
	t.Run("tokens create --issue", func(t *testing.T) {
		env, dir := offerEnv(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
		_, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{ //nolint:gosec // test-only bearer credential
			PlaintextToken: "operator-token", Actor: "tester", AdminActor: db.BootstrapActor,
		})
		require.NoError(t, err)
		t.Setenv("KATA_AUTH_TOKEN", "operator-token")
		_, issue := registeredCheckout(t, env, dir)

		_, stderr, err := runAtTerminal(t, env, dir, "y\n", "tokens", "create", "--issue", issue.ShortID,
			"--actor", "worker", "--expires-in", "1h", "--token-file", privateTokenFilePath(t))

		// An identity daemon's user token can run init but not mint scoped
		// tokens, so the command still fails after the lookup.
		require.Error(t, err)
		assert.Contains(t, stderr, cli.InitOfferPrompt)
		assert.Equal(t, "spoke-project", boundName(t, dir))
	})
}

func TestInitOfferKeepsWorkspaceLimits(t *testing.T) {
	env, parent := offerEnv(t)
	parentBinding := []byte("version = 1\n[project]\nname = \"spoke-project\"\n")
	require.NoError(t, os.WriteFile(filepath.Join(parent, config.ProjectConfigFilename), parentBinding, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(parent, ".gitignore"), []byte("bin/\n"), 0o600))
	child := filepath.Join(parent, "child")
	require.NoError(t, os.Mkdir(child, 0o750))

	_, stderr, err := runAtTerminal(t, env, child, "y\n", "create", "fix login")

	assert.Equal(t, "project_binding_conflict", clitest.RequireCLIError(t, err, cli.ExitConflict).Code)
	assert.Contains(t, stderr, cli.InitOfferPrompt)
	got, readErr := os.ReadFile(filepath.Join(parent, config.ProjectConfigFilename)) //nolint:gosec // test-controlled path
	require.NoError(t, readErr)
	assert.Equal(t, parentBinding, got)
	ignore, readErr := os.ReadFile(filepath.Join(parent, ".gitignore")) //nolint:gosec // test-controlled path
	require.NoError(t, readErr)
	assert.Equal(t, "bin/\n", string(ignore))
	assert.NoFileExists(t, filepath.Join(parent, ".kata.local.toml"))
	_, err = env.DB.ProjectByName(t.Context(), "spoke-project")
	require.ErrorIs(t, err, db.ErrNotFound)
}

func TestInitOfferDoesNotAsk(t *testing.T) {
	unlinked := func(args ...string) func(*testing.T, *testenv.Env, string) []string {
		return func(*testing.T, *testenv.Env, string) []string { return args }
	}
	withIssue := func(build func(short string) []string) func(*testing.T, *testenv.Env, string) []string {
		return func(t *testing.T, env *testenv.Env, dir string) []string {
			_, issue := registeredCheckout(t, env, dir)
			return build(issue.ShortID)
		}
	}
	cases := map[string]struct {
		setup    func(*testing.T, *testenv.Env, string) []string
		terminal bool
		noGit    bool
		// fails marks cases whose command still fails as it does without a
		// terminal, so a case can't pass by failing earlier for another reason.
		fails bool
		// noProject marks cases that must leave no project behind.
		noProject bool
	}{
		"json":              {setup: unlinked("create", "fix login", "--json"), terminal: true, fails: true},
		"agent":             {setup: unlinked("create", "fix login", "--agent"), terminal: true, fails: true},
		"quiet":             {setup: unlinked("create", "fix login", "--quiet"), terminal: true, fails: true},
		"piped stdin":       {setup: unlinked("create", "fix login"), fails: true},
		"close --dry":       {setup: unlinked("close", "abc4", "--wontfix", "-m", closeReason, "--dry"), terminal: true, fails: true, noProject: true},
		"move --dry":        {setup: unlinked("move", "abc4", "other-project", "--dry"), terminal: true, fails: true, noProject: true},
		"invalid priority":  {setup: unlinked("create", "fix login", "--priority", "42"), terminal: true, fails: true},
		"other project":     {setup: unlinked("comment", "other-project#abc4", "-m", "hi"), terminal: true, fails: true},
		"--project":         {setup: unlinked("create", "fix login", "--project", "missing-project"), terminal: true, fails: true},
		"no git":            {setup: unlinked("create", "fix login"), terminal: true, noGit: true, fails: true},
		"archived":          {setup: archivedCheckout("comment", "abc4", "-m", "done here"), terminal: true, fails: true},
		"archived create":   {setup: archivedCheckout("create", "fix login"), terminal: true, fails: true},
		"show":              {setup: withIssue(func(s string) []string { return []string{"show", s} }), terminal: true, fails: true},
		"cron request list": {setup: unlinked("cron", "request", "list"), terminal: true, fails: true, noProject: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			env, dir := offerEnv(t)
			if tc.noGit {
				dir = t.TempDir()
			}
			args := tc.setup(t, env, dir)
			var want *cli.Error
			if tc.fails {
				clitest.StubIsTTY(t, false)
				_, _, wantErr := runTyped(t, env, dir, "y\n", args...)
				require.Error(t, wantErr)
				require.ErrorAs(t, wantErr, &want)
			}
			clitest.StubIsTTY(t, tc.terminal)

			_, stderr, err := runTyped(t, env, dir, "y\n", args...)

			assert.NotContains(t, stderr, cli.InitOfferPrompt)
			assert.NoFileExists(t, filepath.Join(dir, config.ProjectConfigFilename))
			if tc.fails {
				assert.Equal(t, want.Message, clitest.RequireCLIError(t, err, want.ExitCode).Message)
			}
			if tc.noProject {
				_, err := env.DB.ProjectByName(t.Context(), "spoke-project")
				require.ErrorIs(t, err, db.ErrNotFound)
			}
		})
	}
}

// TestInitOfferSkipsWhenStderrRedirected: stdin and stdout are terminals but
// stderr is a file, so the prompt would be invisible and Kata must return its
// original error without prompting or reading stdin.
func TestInitOfferSkipsWhenStderrRedirected(t *testing.T) {
	env, dir := offerEnv(t)
	clitest.StubIsTTY(t, false)
	_, _, want := runTyped(t, env, dir, "y\n", "create", "fix login")
	wantErr := clitest.RequireCLIError(t, want, cli.ExitNotFound)

	errFile, err := os.Create(filepath.Join(t.TempDir(), "stderr")) //nolint:gosec // test-controlled path
	require.NoError(t, err)
	defer func() { _ = errFile.Close() }()
	saved := cli.IsTTY
	cli.IsTTY = func(f *os.File) bool { return f.Fd() != errFile.Fd() }
	t.Cleanup(func() { cli.IsTTY = saved })
	// An unwritten pipe blocks a read, so a prompt that waits fails the test.
	pr, pw, err := os.Pipe()
	require.NoError(t, err)
	defer func() { _ = pr.Close(); _ = pw.Close() }()
	clitest.ResetFlags(t)
	out, err := os.Create(filepath.Join(t.TempDir(), "stdout")) //nolint:gosec // test-controlled path
	require.NoError(t, err)
	defer func() { _ = out.Close() }()
	cmd := clitest.NewRootCmd()
	cmd.SetIn(pr)
	cmd.SetOut(out)
	cmd.SetErr(errFile)
	cmd.SetArgs([]string{"--workspace", dir, "create", "fix login"})
	cmd.SetContext(clitest.ContextWithBaseURL(t.Context(), env.URL))
	done := make(chan error, 1)
	go func() { done <- cmd.Execute() }()

	var runErr error
	select {
	case runErr = <-done:
	case <-time.After(10 * time.Second):
		_ = pw.Close()
		t.Fatal("kata waited for input on an invisible prompt")
	}

	got, readErr := os.ReadFile(errFile.Name())
	require.NoError(t, readErr)
	assert.NotContains(t, string(got), cli.InitOfferPrompt)
	assert.Equal(t, wantErr.Message, clitest.RequireCLIError(t, runErr, wantErr.ExitCode).Message)
	assert.NoFileExists(t, filepath.Join(dir, config.ProjectConfigFilename))
}

func TestInitOfferBindingNamesUnknownProject(t *testing.T) {
	const reason = closeReason
	bind := func(t *testing.T, dir, name string) []byte {
		t.Helper()
		require.NoError(t, config.WriteProjectConfig(dir, name))
		bs, err := os.ReadFile(filepath.Join(dir, config.ProjectConfigFilename)) //nolint:gosec // test-controlled path
		require.NoError(t, err)
		return bs
	}
	t.Run("alias unregistered, no", func(t *testing.T) {
		env, dir := offerEnv(t)
		before := bind(t, dir, "named-project")
		clitest.StubIsTTY(t, false)
		_, _, want := clitest.RunCLIWithErr(t, env, dir, "close", "abc4", "--wontfix", "-m", reason)
		wantErr := clitest.RequireCLIError(t, want, cli.ExitNotFound)

		_, stderr, err := runAtTerminal(t, env, dir, "n\n", "close", "abc4", "--wontfix", "-m", reason)

		assert.Contains(t, stderr, cli.InitOfferPrompt)
		assert.Equal(t, wantErr.Message, clitest.RequireCLIError(t, err, wantErr.ExitCode).Message)
		after, readErr := os.ReadFile(filepath.Join(dir, config.ProjectConfigFilename)) //nolint:gosec // test-controlled path
		require.NoError(t, readErr)
		assert.Equal(t, before, after)
		_, err = env.DB.ProjectByName(t.Context(), "spoke-project")
		require.ErrorIs(t, err, db.ErrNotFound)
		_, err = env.DB.ProjectByName(t.Context(), "named-project")
		require.ErrorIs(t, err, db.ErrNotFound)
	})
	t.Run("alias unregistered, yes", func(t *testing.T) {
		env, dir := offerEnv(t)
		bind(t, dir, "named-project")

		_, stderr, err := runAtTerminal(t, env, dir, "y\n", "close", "abc4", "--wontfix", "-m", reason)

		assert.Contains(t, stderr, cli.InitOfferPrompt)
		_, lookupErr := env.DB.ProjectByName(t.Context(), "named-project")
		require.NoError(t, lookupErr)
		assert.Equal(t, "issue_not_found", clitest.RequireCLIError(t, err, cli.ExitNotFound).Code)
	})
	for _, answer := range []string{"y", "n"} {
		t.Run("alias on active project, "+answer, func(t *testing.T) {
			env, dir := offerEnv(t)
			_, issue := registeredCheckout(t, env, dir)
			before := bind(t, dir, "named-project")
			clitest.StubIsTTY(t, false)
			_, _, want := clitest.RunCLIWithErr(t, env, dir, "close", issue.ShortID, "--wontfix", "-m", reason)
			wantErr := clitest.RequireCLIError(t, want, cli.ExitNotFound)

			_, stderr, err := runAtTerminal(t, env, dir, answer+"\n", "close", issue.ShortID, "--wontfix", "-m", reason)

			assert.Contains(t, stderr, cli.InitOfferPrompt)
			got, ok := errors.AsType[*cli.Error](err)
			require.True(t, ok, "%v", err)
			if answer == "y" {
				assert.Equal(t, "project_alias_conflict", got.Code)
			} else {
				assert.Equal(t, wantErr.Message, got.Message)
			}
			still, err := env.DB.IssueByID(t.Context(), issue.ID)
			require.NoError(t, err)
			assert.Equal(t, "open", still.Status)
			after, readErr := os.ReadFile(filepath.Join(dir, config.ProjectConfigFilename)) //nolint:gosec // test-controlled path
			require.NoError(t, readErr)
			assert.Equal(t, before, after)
		})
	}
}

// An empty noninteractive edit in an unlinked folder keeps main's error: the
// missing workspace project, rather than a complaint about missing edit options.
func TestInitOfferEmptyEditKeepsMissingWorkspaceError(t *testing.T) {
	env, dir := offerEnv(t)
	clitest.StubIsTTY(t, false)

	_, _, wantErr := runTyped(t, env, dir, "", "edit", "abc4", "--title", "x", "--json")
	require.Error(t, wantErr)
	var want *cli.Error
	require.ErrorAs(t, wantErr, &want)
	require.NotContains(t, want.Message, "pass at least one of")

	_, _, err := runTyped(t, env, dir, "", "edit", "abc4", "--json")

	got := clitest.RequireCLIError(t, err, want.ExitCode)
	assert.Equal(t, want.Message, got.Message)
	assert.NotContains(t, got.Message, "pass at least one of")
}
