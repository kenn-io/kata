package gitlabsync

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/issuesync"
)

func boundSession(t *testing.T, f *fakeGitLab) *httpSession {
	t.Helper()
	s, err := f.fetcher(t).ForBinding(t.Context(), f.config(true, "").Binding())
	require.NoError(t, err)
	return s.(*httpSession)
}

func TestResolveProjectByNestedPathThenAddressByNumericID(t *testing.T) {
	f := newFakeGitLab(t)
	s, err := f.fetcher(t).ForBinding(t.Context(), Binding{Host: f.host, ProjectPath: "Example-Group/sub-group/example-project.git"})
	require.NoError(t, err)
	p, err := s.Project(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(4242), p.ID)
	assert.Equal(t, "example-group/sub-group/example-project", p.PathWithNamespace)
	require.Len(t, f.requests, 1)
	assert.Equal(t, "/api/v4/projects/Example-Group%2Fsub-group%2Fexample-project", f.requests[0].Path)
	_, err = s.Issues(t.Context(), nil)
	require.ErrorContains(t, err, "no verified project ID", "a path-only session cannot list issues")
}

func TestIssuesFollowPaginationWithScopedBearer(t *testing.T) {
	f := newFakeGitLab(t)
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for i := 1; i <= 5; i++ {
		f.addIssue(i, "issue", "opened", base.Add(time.Duration(i)*time.Minute))
	}
	f.addIssue(6, "secret", "opened", base).Confidential = true
	issues, err := boundSession(t, f).Issues(t.Context(), new(base.Add(90*time.Second)))
	require.NoError(t, err)
	var iids []int
	for _, issue := range issues {
		iids = append(iids, issue.IID)
	}
	assert.Equal(t, []int{2, 3, 4, 5}, iids)
	reqs := f.requestsTo(http.MethodGet, "/api/v4/projects/4242/issues")
	require.Len(t, reqs, 2, "two pages of two")
	for _, r := range reqs {
		assert.Equal(t, "Bearer "+fakeToken, r.Auth)
		assert.Equal(t, "2026-11-01T00:01:30Z", r.Query.Get("updated_after"))
		assert.Equal(t, "false", r.Query.Get("confidential"))
		assert.Equal(t, "all", r.Query.Get("state"))
	}
}

func TestIssuesRejectRowsFromAnotherProject(t *testing.T) {
	f := newFakeGitLab(t)
	f.addIssue(1, "moved", "opened", time.Now()).ProjectID = 1
	_, err := boundSession(t, f).Issues(t.Context(), nil)
	require.ErrorContains(t, err, "outside the bound project")
}

func TestGuardRefusesOtherProjectsHostsAndQueries(t *testing.T) {
	f := newFakeGitLab(t)
	s := boundSession(t, f)
	for _, target := range []string{
		"https://" + f.host + "/api/v4/projects/1/issues",
		"https://" + f.host + "/api/v4/projects/example-group%2Fother",
		"https://" + f.host + "/api/v4/user",
		"https://" + f.host + "/api/v4/projects/4242/../1",
		"http://" + f.host + "/api/v4/projects/4242",
		"https://gitlab.com/api/v4/projects/4242",
	} {
		var out any
		_, err := s.do(t.Context(), request{method: http.MethodGet, url: target, out: &out, resource: "probe"})
		require.ErrorContains(t, err, "egress blocked", target)
		assert.NotContains(t, err.Error(), fakeToken)
	}
	var out any
	_, err := s.do(t.Context(), request{method: http.MethodPost, url: "https://" + f.host + "/api/graphql", body: graphQLBody{Query: "query { currentUser { id } }", Variables: map[string]any{"fullPath": f.project.PathWithNamespace, "iids": []string{"1"}}}, out: &out, resource: "probe"})
	require.ErrorContains(t, err, "egress blocked")
	_, err = s.do(t.Context(), request{method: http.MethodPost, url: "https://" + f.host + "/api/graphql", body: graphQLBody{Query: hierarchyQuery, Variables: map[string]any{"fullPath": "example-group/other", "iids": []string{"1"}}}, out: &out, resource: "probe"})
	require.ErrorContains(t, err, "egress blocked")
	assert.Empty(t, f.requests, "no blocked request reached the server")
}

func TestRedirectIsNeverFollowed(t *testing.T) {
	f := newFakeGitLab(t)
	f.fail(http.MethodGet, "/api/v4/projects/4242", http.StatusMovedPermanently)
	_, err := boundSession(t, f).Project(t.Context())
	require.ErrorContains(t, err, "redirect refused")
	assert.Len(t, f.requests, 1)
}

func TestReadsRetryRateLimitsAndServerErrorsWithinBudget(t *testing.T) {
	f := newFakeGitLab(t)
	f.addIssue(1, "one", "opened", time.Now())
	f.fail(http.MethodGet, "/api/v4/projects/4242/issues", http.StatusTooManyRequests, http.StatusBadGateway)
	issues, err := boundSession(t, f).Issues(t.Context(), nil)
	require.NoError(t, err)
	assert.Len(t, issues, 1)
	assert.Len(t, f.requestsTo(http.MethodGet, "/api/v4/projects/4242/issues"), 3)
	assert.Equal(t, []time.Duration{5 * time.Second, 2 * time.Second}, f.slept, "Retry-After honoured, then linear backoff")

	f.fail(http.MethodGet, "/api/v4/projects/4242/issues", 500, 500, 500, 500)
	_, err = boundSession(t, f).Issues(t.Context(), nil)
	var status *issuesync.StatusError
	require.ErrorAs(t, err, &status)
	assert.Equal(t, 500, status.HTTPStatus)
}

func TestErrorDetailsAreRedacted(t *testing.T) {
	f := newFakeGitLab(t)
	f.fail(http.MethodGet, "/api/v4/projects/4242", http.StatusForbidden)
	_, err := boundSession(t, f).Project(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "HTTP 403")
	assert.Contains(t, err.Error(), "[redacted]")
	assert.NotContains(t, err.Error(), fakeToken)
	var status *issuesync.StatusError
	require.ErrorAs(t, err, &status)
	assert.True(t, status.AuthFailure)
}

func TestNotesPaginateInCreationOrder(t *testing.T) {
	f := newFakeGitLab(t)
	f.addIssue(1, "one", "opened", time.Now())
	for i := int64(1); i <= 3; i++ {
		f.notes[1] = append(f.notes[1], Note{ID: i, Body: "note", Author: &User{Username: "example-author"}})
	}
	notes, err := boundSession(t, f).Notes(t.Context(), 1)
	require.NoError(t, err)
	assert.Len(t, notes, 3)
	reqs := f.requestsTo(http.MethodGet, "/api/v4/projects/4242/issues/1/notes")
	require.Len(t, reqs, 2)
	assert.Equal(t, "asc", reqs[0].Query.Get("sort"))
}

func TestParentsDistinguishLocalExternalAndUnsupported(t *testing.T) {
	f := newFakeGitLab(t)
	f.addIssue(1, "parent", "opened", time.Now())
	f.addIssue(2, "task", "opened", time.Now())
	f.addIssue(3, "epic child", "opened", time.Now())
	f.parents[2] = "gid://gitlab/WorkItem/900001"
	f.parents[3] = "gid://gitlab/WorkItem/77"
	f.external[3] = true
	data, err := boundSession(t, f).Parents(t.Context(), f.project.PathWithNamespace, []int{1, 2, 3, 99})
	require.NoError(t, err)
	assert.Equal(t, ParentScanComplete, data.Scan)
	assert.Equal(t, map[int]int64{2: 900001}, data.ParentOf)
	assert.True(t, data.Authoritative(1))
	assert.True(t, data.Authoritative(2))
	assert.False(t, data.Authoritative(3), "an epic or cross-project parent keeps the existing link")
	assert.False(t, data.Authoritative(99), "an unreadable child is not scanned")

	f.noHierarchy = true
	data, err = boundSession(t, f).Parents(t.Context(), f.project.PathWithNamespace, []int{1})
	require.NoError(t, err)
	assert.Equal(t, ParentScanUnsupported, data.Scan)
}

type recordingRunner struct {
	calls  [][]string
	output map[string]string
	fail   map[string]bool
}

func (r *recordingRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	call := append([]string{name}, args...)
	r.calls = append(r.calls, call)
	key := strings.Join(call, " ")
	if r.fail[key] {
		return nil, errors.New("exit status 1")
	}
	return []byte(r.output[key]), nil
}

func TestCredentialsAreHostScoped(t *testing.T) {
	t.Setenv(AllowedHostsEnv, "gitlab.example")
	t.Setenv("KATA_GITLAB_TOKEN", "glpat-env-secret")
	runner := &recordingRunner{output: map[string]string{ //nolint:gosec // G101: fake fixture value, not a credential.
		"glab config get token --host gitlab.example -g":     "glpat-stored-example\n",
		"glab config get is_oauth2 --host gitlab.example -g": "false\n",
	}}
	r := NewCredentialResolver(config.GitLabSyncConfig{}, runner)
	kind, err := r.ResolveKind(t.Context(), Binding{Host: "gitlab.com", ProjectPath: "example-group/example-project"})
	require.NoError(t, err)
	assert.Equal(t, CredentialKindEnv, kind)
	assert.Empty(t, runner.calls, "the env token for gitlab.com needs no broker")

	c, err := r.resolve(t.Context(), Binding{Host: "gitlab.example"})
	require.NoError(t, err)
	assert.Equal(t, resolvedCredential{kind: CredentialKindGlab, token: "glpat-stored-example"}, c, "the gitlab.com env token never reaches another host") //nolint:gosec // G101: fake fixture value.
	assert.Equal(t, [][]string{{"glab", "config", "get", "is_oauth2", "--host", "gitlab.example", "-g"}, {"glab", "config", "get", "token", "--host", "gitlab.example", "-g"}}, runner.calls)

	_, err = r.ResolveKind(t.Context(), Binding{Host: "untrusted.example", ProjectPath: "example-group/example-project"})
	require.ErrorContains(t, err, "not trusted")
}

func TestGlabOAuthRefreshesBeforeReadingAndMissingTokenFailsCleanly(t *testing.T) {
	runner := &recordingRunner{output: map[string]string{ //nolint:gosec // G101: fake fixture value.
		"glab config get is_oauth2 --host gitlab.com -g":    "true",
		"glab config get api_host --host gitlab.com -g":     "gitlab.com\n",
		"glab config get api_protocol --host gitlab.com -g": "https\n",
		"glab config get token --host gitlab.com -g":        "oauth-token",
	}}
	r := NewCredentialResolver(config.GitLabSyncConfig{}, runner)
	kind, err := r.ResolveKind(t.Context(), Binding{Host: "gitlab.com", ProjectPath: "example-group/example-project"})
	require.NoError(t, err)
	assert.Equal(t, CredentialKindGlab, kind)
	assert.Contains(t, runner.calls, []string{"glab", "auth", "status", "--hostname", "gitlab.com"}, "glab refreshes an expiring OAuth token")
	assert.Equal(t, []string{"glab", "config", "get", "token", "--host", "gitlab.com", "-g"}, runner.calls[len(runner.calls)-1], "the token is read after refresh")

	empty := NewCredentialResolver(config.GitLabSyncConfig{}, &recordingRunner{fail: map[string]bool{"glab config get token --host gitlab.com -g": true}})
	_, err = empty.ResolveKind(t.Context(), Binding{Host: "gitlab.com", ProjectPath: "example-group/example-project"})
	require.ErrorContains(t, err, "glab auth login --hostname gitlab.com")
}

// glab's OAuth probe calls the API endpoint from its config. Kata runs it only
// when that endpoint is https on the exact binding host, the same origin its
// own guarded transport would use.
func TestGlabOAuthProbeRunsOnlyWhenPinnedToBindingHost(t *testing.T) {
	for name, tc := range map[string]struct {
		apiHost, protocol string
		allowed           bool
		wantErr           string
	}{
		"unset":            {"", "https", true, ""},
		"same host":        {"GitLab.com", "https", true, ""},
		"other host":       {"gitlab.example", "https", false, "glab sends gitlab.com API calls to https://gitlab.example"},
		"plain http":       {"gitlab.com", "http", false, "glab sends gitlab.com API calls to http://gitlab.com"},
		"unset plain http": {"", "http", false, "glab sends gitlab.com API calls to http://gitlab.com"},
		"host with port":   {"gitlab.com:8443", "https", false, "glab sends gitlab.com API calls to https://gitlab.com:8443"},
	} {
		t.Run(name, func(t *testing.T) {
			runner := &recordingRunner{output: map[string]string{ //nolint:gosec // G101: fake fixture value.
				"glab config get is_oauth2 --host gitlab.com -g":    "true\n",
				"glab config get api_host --host gitlab.com -g":     tc.apiHost + "\n",
				"glab config get api_protocol --host gitlab.com -g": tc.protocol + "\n",
				"glab config get token --host gitlab.com -g":        "oauth-token\n",
			}}
			_, err := NewCredentialResolver(config.GitLabSyncConfig{}, runner).ResolveKind(t.Context(), Binding{Host: "gitlab.com", ProjectPath: "example-group/example-project"})
			probed := slices.ContainsFunc(runner.calls, func(c []string) bool { return len(c) > 1 && c[1] == "auth" })
			if tc.allowed {
				require.NoError(t, err)
				assert.True(t, probed)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
			assert.False(t, probed, "an unpinned endpoint never receives the credential")
		})
	}
}

func TestGlabBrokerEnvAndParsing(t *testing.T) {
	dropped := []string{"GITLAB_API_HOST", "GITLAB_TOKEN", "GITLAB_ACCESS_TOKEN", "OAUTH_TOKEN", "GITLAB_HOST", "GITLAB_URI", "GLAB_DEBUG_HTTP", "CI_JOB_TOKEN", "GLAB_ENABLE_CI_AUTOLOGIN", "NO_PROMPT", "GITLAB_SUBFOLDER"}
	for _, name := range dropped {
		t.Setenv(name, "example-value")
	}
	t.Setenv("GLAB_CONFIG_DIR", t.TempDir())
	t.Setenv("GITLAB_CLIENT_ID", "example-client")
	env := glabEnv()
	names := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		names = append(names, name)
	}
	for _, name := range dropped {
		assert.NotContains(t, names, name)
	}
	for _, name := range []string{"PATH", "GLAB_CONFIG_DIR", "GITLAB_CLIENT_ID", "GLAB_NO_PROMPT", "GLAB_CHECK_UPDATE", "GLAB_SEND_TELEMETRY"} {
		assert.Contains(t, names, name)
	}

	_, err := execCommandRunner{}.Run(t.Context(), "sh", "-c", "true")
	require.ErrorContains(t, err, "unsupported command")

	noticed := NewCredentialResolver(config.GitLabSyncConfig{}, &recordingRunner{output: map[string]string{ //nolint:gosec // G101: fake fixture value.
		"glab config get is_oauth2 --host gitlab.com -g": "false\n",
		"glab config get token --host gitlab.com -g":     "GLAB WARNING: example notice\nglpat-stored-example\n",
	}})
	c, err := noticed.resolve(t.Context(), Binding{Host: "gitlab.com", ProjectPath: "example-group/example-project", ProjectID: 1})
	require.NoError(t, err)
	assert.Equal(t, "glpat-stored-example", c.token)

	bad := NewCredentialResolver(config.GitLabSyncConfig{}, &recordingRunner{output: map[string]string{"glab config get token --host gitlab.com -g": "two words\n"}})
	_, err = bad.resolve(t.Context(), Binding{Host: "gitlab.com", ProjectPath: "example-group/example-project", ProjectID: 1})
	require.ErrorContains(t, err, "glab returned an unusable token")
	assert.NotContains(t, err.Error(), "two words")

	assert.Equal(t, "glab-cli failed on global-id", redactTokenMaterial("glab-cli failed on global-id"))
}

// The broker passes glab only the environment it needs to find its config,
// and runs it outside any repository so local configuration cannot apply.
func TestGlabBrokerIsolatesEnvironmentAndWorkingDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-backed glab broker fixture requires POSIX sh")
	}
	bin := t.TempDir()
	script := "#!/bin/sh\nenv | cut -d= -f1 | sort\necho \"PWD=$(pwd)\"\nif [ -e .git ]; then echo REPO; fi\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "glab"), []byte(script), 0o700)) // #nosec G306 -- test helper executable
	repo := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git", "glab-cli"), 0o700))
	t.Chdir(repo)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	for _, name := range []string{"GITLAB_API_HOST", "GITLAB_TOKEN", "GITLAB_URI", "GLAB_DEBUG_HTTP", "CI_JOB_TOKEN", "GLAB_ENABLE_CI_AUTOLOGIN", "NO_PROMPT", "GITLAB_SUBFOLDER"} {
		t.Setenv(name, "example-value")
	}
	t.Setenv("GLAB_CONFIG_DIR", t.TempDir())
	t.Setenv("GITLAB_CLIENT_ID", "example-client")
	out, err := execCommandRunner{}.Run(t.Context(), "glab", "config", "get", "token", "--host", "gitlab.com", "-g")
	require.NoError(t, err)
	names := strings.Fields(string(out))
	for _, name := range []string{"GITLAB_API_HOST", "GITLAB_TOKEN", "GITLAB_URI", "GLAB_DEBUG_HTTP", "CI_JOB_TOKEN", "GLAB_ENABLE_CI_AUTOLOGIN", "NO_PROMPT", "GITLAB_SUBFOLDER"} {
		assert.NotContains(t, names, name)
	}
	for _, name := range []string{"PATH", "GLAB_CONFIG_DIR", "GITLAB_CLIENT_ID", "GLAB_NO_PROMPT", "GLAB_CHECK_UPDATE", "GLAB_SEND_TELEMETRY"} {
		assert.Contains(t, names, name)
	}
	assert.NotContains(t, names, "REPO", "glab runs outside any repository")
	assert.NotContains(t, string(out), "PWD="+repo)
}

// glab finds repository-local config through git's upward discovery, so a
// TMPDIR inside a repository must not place the broker's directory in it.
func TestGlabBrokerStopsRepositoryDiscoveryAboveTempDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-backed glab broker fixture requires POSIX sh")
	}
	git, err := exec.LookPath("git")
	require.NoError(t, err)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GLAB_CONFIG_DIR", t.TempDir())
	repo := t.TempDir()
	initCmd := exec.CommandContext(t.Context(), git, "init", "-q", repo) // #nosec G204 -- fixed test command.
	require.NoError(t, initCmd.Run())
	tmp := filepath.Join(repo, "tmp")
	require.NoError(t, os.Mkdir(tmp, 0o700))
	t.Setenv("TMPDIR", tmp)

	bin := t.TempDir()
	script := "#!/bin/sh\nif " + git + " rev-parse --show-toplevel >/dev/null 2>&1; then echo REPO; else echo NOREPO; fi\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "glab"), []byte(script), 0o700)) // #nosec G306 -- test helper executable
	t.Setenv("PATH", bin+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")

	control := exec.CommandContext(t.Context(), filepath.Join(bin, "glab")) // #nosec G204 -- fixed test command.
	control.Dir = tmp
	out, err := control.Output()
	require.NoError(t, err)
	require.Equal(t, "REPO\n", string(out), "control: git discovers the repository above TMPDIR")

	out, err = execCommandRunner{}.Run(t.Context(), "glab", "config", "get", "token", "--host", "gitlab.com", "-g")
	require.NoError(t, err)
	assert.Equal(t, "NOREPO\n", string(out), "glab cannot discover a repository above its working directory")
}

func TestGlabBrokerDropsEnvTokensThatIgnoreHost(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-backed glab broker fixture requires POSIX sh")
	}
	dir := t.TempDir()
	script := "#!/bin/sh\nif [ -n \"$GITLAB_TOKEN$GITLAB_ACCESS_TOKEN$OAUTH_TOKEN$GITLAB_HOST\" ]; then echo leaked; else echo \"$*\"; fi\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "glab"), []byte(script), 0o700)) // #nosec G306 -- test helper executable
	t.Setenv("PATH", dir)
	t.Setenv("GITLAB_TOKEN", "glpat-env")
	t.Setenv("GITLAB_HOST", "gitlab.example")
	out, err := execCommandRunner{}.Run(t.Context(), "glab", "config", "get", "token", "--host", "gitlab.com", "-g")
	require.NoError(t, err)
	assert.Equal(t, "config get token --host gitlab.com -g\n", string(out))
}

func TestParseRemoteSupportsNestedGroupsAndTrust(t *testing.T) {
	t.Setenv(AllowedHostsEnv, "gitlab.example:8443")
	for remote, want := range map[string]Binding{
		"git@gitlab.com:example-group/sub/example-project.git":          {Host: "gitlab.com", ProjectPath: "example-group/sub/example-project"},
		"https://gitlab.com/example-group/example-project.git":          {Host: "gitlab.com", ProjectPath: "example-group/example-project"},
		"ssh://git@gitlab.com:2222/example-group/example-project.git":   {Host: "gitlab.com", ProjectPath: "example-group/example-project"},
		"https://gitlab.example:8443/example-group/a/b/example-project": {Host: "gitlab.example:8443", ProjectPath: "example-group/a/b/example-project"},
		"gitlab.com/example-group/example-project":                      {Host: "gitlab.com", ProjectPath: "example-group/example-project"},
	} {
		got, err := ParseRemote(remote)
		require.NoError(t, err, remote)
		assert.Equal(t, want, got, remote)
	}
	for _, remote := range []string{"git@github.com:example-org/example-repo.git", "https://gitlab.example/example-group/example-project", "https://gitlab.com/example-project", "https://gitlab.com/a/../b"} {
		_, err := ParseRemote(remote)
		assert.Error(t, err, remote)
	}
}

// glab 1.87 writes a NO_PROMPT deprecation warning to stdout ahead of the
// token, which once produced an invalid Authorization header.
func TestGlabBrokerReadsTokenPastStdoutWarnings(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-backed glab broker fixture requires POSIX sh")
	}
	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		"if [ -n \"$NO_PROMPT\" ]; then echo 'DEPRECATION WARNING: The environment variable NO_PROMPT has been deprecated.'; fi\n" +
		"case \"$*\" in *is_oauth2*) echo false ;; *token*) echo 'GLAB WARNING: example notice'; echo glpat-stored-example ;; esac\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "glab"), []byte(script), 0o700)) // #nosec G306 -- test helper executable
	t.Setenv("PATH", dir)
	t.Setenv("NO_PROMPT", "1") // inherited by the daemon; the broker strips it
	r := NewCredentialResolver(config.GitLabSyncConfig{}, nil)
	c, err := r.resolve(t.Context(), Binding{Host: "gitlab.com", ProjectPath: "example-group/example-project", ProjectID: 1})
	require.NoError(t, err)
	assert.Equal(t, "glpat-stored-example", c.token)
}

// syntheticOAuthToken has no glpat- style prefix, like a glab OAuth token.
const syntheticOAuthToken = "0f3c9a1b7d2e4f60a8b1c3d5e7f90123456789abcdef0123456789abcdef0123" //nolint:gosec // G101: synthetic fixture value. gitleaks:allow

type failingTransport struct{ message string }

func (t failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New(t.message)
}

func TestUnprefixedCredentialNeverAppearsInErrors(t *testing.T) {
	f := newFakeGitLab(t)
	f.token = syntheticOAuthToken
	s := boundSession(t, f)

	f.fail(http.MethodGet, "/api/v4/projects/4242", http.StatusForbidden)
	_, err := s.Project(t.Context())
	require.ErrorContains(t, err, "HTTP 403")
	assert.NotContains(t, err.Error(), syntheticOAuthToken, "REST error detail")

	f.graphQLError = "token " + syntheticOAuthToken + " is not valid for workItems"
	_, err = s.Parents(t.Context(), f.project.PathWithNamespace, []int{1})
	require.ErrorContains(t, err, "GitLab hierarchy query failed")
	assert.NotContains(t, err.Error(), syntheticOAuthToken, "GraphQL error message")

	t.Setenv("EXAMPLE_GITLAB_TOKEN", syntheticOAuthToken)
	resolver := NewCredentialResolver(config.GitLabSyncConfig{TokenEnv: "EXAMPLE_GITLAB_TOKEN", TokenHost: f.host}, failingRunner{t: t}) //nolint:gosec // G101: env var name and host selector.
	broken := NewHTTPFetcher(HTTPFetcherConfig{Client: &http.Client{Transport: failingTransport{message: "proxy rejected " + syntheticOAuthToken + " on upstream dial"}}, Credentials: resolver, Sleep: func(context.Context, time.Duration) error { return nil }})
	session, err := broken.ForBinding(t.Context(), f.config(true, "").Binding())
	require.NoError(t, err)
	_, err = session.Project(t.Context())
	require.ErrorContains(t, err, "request failed")
	assert.NotContains(t, err.Error(), syntheticOAuthToken, "transport error")
}

func TestStatusReadsAndWritesRefuseMovedIssue(t *testing.T) {
	f := newFakeGitLab(t)
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	moved := f.addIssue(1, "Moved elsewhere", "closed", now)
	moved.MovedToID = new(int64(777001))
	normal := f.addIssue(2, "Still here", "opened", now)
	s := boundSession(t, f)
	cfg := f.config(true, "two-way")

	_, err := s.ReadStatus(t.Context(), cfg, moved.ID, moved.IID)
	var statusErr *issuesync.StatusError
	require.ErrorAs(t, err, &statusErr)
	assert.True(t, statusErr.Blocked)
	assert.Contains(t, statusErr.Message, "moved")
	assert.Contains(t, statusErr.Message, "777001")

	results := s.ReadStatuses(t.Context(), cfg, []StatusTarget{
		{IssueID: moved.ID, IID: moved.IID},
		{IssueID: normal.ID, IID: normal.IID},
	})
	require.Len(t, results, 2)
	require.ErrorAs(t, results[moved.ID].Err, &statusErr)
	assert.True(t, statusErr.Blocked)
	require.NoError(t, results[normal.ID].Err)
	assert.Equal(t, "open", results[normal.ID].Observation.Status)

	admit := func() error { return nil }
	for _, desired := range []string{"open", "closed"} {
		_, err = s.WriteStatus(t.Context(), cfg, moved.ID, moved.IID, desired, admit)
		require.ErrorAs(t, err, &statusErr)
		assert.True(t, statusErr.Blocked)
	}
	assert.Empty(t, f.writes, "status writes must never mutate a moved GitLab issue")
	assert.Empty(t, f.requestsTo(http.MethodPut, "/api/v4/projects/4242/issues/1"))
}
