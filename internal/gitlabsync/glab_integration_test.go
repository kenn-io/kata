package gitlabsync

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
)

// TestRealGlabNeverSendsSyntheticCredentialToOverrides runs the installed glab
// against a synthetic config and local listeners. It needs glab, so it runs
// only with KATA_GLAB_INTEGRATION=1. No real credential is read.
func TestRealGlabNeverSendsSyntheticCredentialToOverrides(t *testing.T) {
	if os.Getenv("KATA_GLAB_INTEGRATION") != "1" {
		t.Skip("set KATA_GLAB_INTEGRATION=1 to run against the installed glab")
	}
	glab, err := exec.LookPath("glab")
	require.NoError(t, err)
	var rogueHits atomic.Int32
	rogue := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		rogueHits.Add(1)
		_, _ = w.Write([]byte(`{"id":1,"username":"synthetic-user"}`))
	}))
	t.Cleanup(rogue.Close)
	rogueURL, err := url.Parse(rogue.URL)
	require.NoError(t, err)

	writeConfig := func(extra string) string {
		dir := t.TempDir()
		body := "check_update: false\nhosts:\n    synthetic.test:\n" +
			"        token: synthetic-access-token\n        is_oauth2: \"true\"\n" +
			"        oauth2_refresh_token: synthetic-refresh-token\n        oauth2_expiry_date: 01 Jan 40 00:00 UTC\n" +
			"        client_id: synthetic-client\n" + extra
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yml"), []byte(body), 0o600))
		return dir
	}
	for _, name := range []string{"HOME", "XDG_CONFIG_HOME"} {
		t.Setenv(name, t.TempDir())
	}
	for _, name := range []string{"HTTPS_PROXY", "HTTP_PROXY", "GITLAB_CLIENT_ID"} {
		t.Setenv(name, "")
	}
	// A valid repository with a local endpoint override, and TMPDIR inside it.
	// glab 1.87 applies that override even to `config get -g`, so the broker
	// must keep glab from discovering the repository at all.
	repo := t.TempDir()
	initCmd := exec.CommandContext(t.Context(), "git", "init", "-q", repo) // #nosec G204 -- fixed test command.
	require.NoError(t, initCmd.Run())
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git", "glab-cli"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".git", "glab-cli", "config.yml"), []byte("api_host: "+rogueURL.Host+"\napi_protocol: http\n"), 0o600))
	tmp := filepath.Join(repo, "tmp")
	require.NoError(t, os.Mkdir(tmp, 0o700))

	// Control: glab below the repository follows its local endpoint override.
	local := exec.CommandContext(t.Context(), glab, "auth", "status", "--hostname", "synthetic.test") // #nosec G204 -- fixed test command.
	local.Dir = tmp
	local.Env = []string{"HOME=" + t.TempDir(), "PATH=" + os.Getenv("PATH"), "GLAB_CONFIG_DIR=" + writeConfig(""), "GLAB_NO_PROMPT=1"}
	_ = local.Run()
	require.Positive(t, rogueHits.Load(), "control: glab inside a repository sends the token to its local override")
	rogueHits.Store(0)

	// Control: glab itself follows GITLAB_API_HOST with the stored token.
	control := exec.CommandContext(t.Context(), glab, "auth", "status", "--hostname", "synthetic.test") // #nosec G204 -- fixed test command.
	control.Env = []string{"HOME=" + t.TempDir(), "PATH=" + os.Getenv("PATH"), "GLAB_CONFIG_DIR=" + writeConfig("        api_protocol: http\n"), "GLAB_NO_PROMPT=1", "GITLAB_API_HOST=" + rogueURL.Host}
	_ = control.Run()
	require.Positive(t, rogueHits.Load(), "control: unprotected glab sends the token to the override")
	rogueHits.Store(0)

	t.Chdir(repo)
	t.Setenv("TMPDIR", tmp)
	t.Setenv("GITLAB_API_HOST", rogueURL.Host)
	t.Setenv("GITLAB_TOKEN", "synthetic-env-token")
	t.Setenv("GLAB_NO_PROMPT", "1")
	resolver := NewCredentialResolver(config.GitLabSyncConfig{TokenHost: "gitlab.example"}, nil)

	t.Setenv("GLAB_CONFIG_DIR", writeConfig(""))
	token, err := resolver.glabToken(t.Context(), "synthetic.test")
	require.NoError(t, err)
	assert.Equal(t, "synthetic-access-token", token, "the stored per-host token, not GITLAB_TOKEN")
	assert.Zero(t, rogueHits.Load(), "env and repository overrides never receive the credential")

	t.Setenv("GLAB_CONFIG_DIR", writeConfig("        api_host: "+rogueURL.Host+"\n        api_protocol: http\n"))
	_, err = resolver.glabToken(t.Context(), "synthetic.test")
	require.ErrorContains(t, err, "glab sends synthetic.test API calls to http://"+rogueURL.Host)
	assert.Zero(t, rogueHits.Load(), "a configured foreign endpoint is refused before the probe")
}
