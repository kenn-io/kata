package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
)

// gitlabCfg builds a config from an env var name and a host selector; neither
// is credential material.
func gitlabCfg(env, host string) config.GitLabSyncConfig {
	return config.GitLabSyncConfig{TokenEnv: env, TokenHost: host}
}

func TestGitLabSyncConfigDefaultsAndHostScope(t *testing.T) {
	c, err := config.NormalizeGitLabSyncConfig(config.GitLabSyncConfig{})
	require.NoError(t, err)
	require.Equal(t, gitlabCfg("KATA_GITLAB_TOKEN", "gitlab.com"), c)
	c, err = config.NormalizeGitLabSyncConfig(gitlabCfg(" EXAMPLE_TOKEN ", " GitLab.Example:8443 "))
	require.NoError(t, err)
	require.Equal(t, gitlabCfg("EXAMPLE_TOKEN", "gitlab.example:8443"), c)
	for _, bad := range []config.GitLabSyncConfig{
		gitlabCfg("bad-name", ""),
		gitlabCfg("", "https://gitlab.example"),
		gitlabCfg("", "gitlab.example/api"),
		gitlabCfg("", "user@gitlab.example"),
		gitlabCfg("", "gitlab.example:http"),
	} {
		_, err := config.NormalizeGitLabSyncConfig(bad)
		require.Error(t, err, "%+v", bad)
	}
}

func TestReadDaemonConfigGitLab(t *testing.T) {
	for body, want := range map[string]*config.GitLabSyncConfig{
		"": new(gitlabCfg("KATA_GITLAB_TOKEN", "gitlab.com")),
		"[gitlab_sync]\ntoken_env='EXAMPLE_TOKEN'\ntoken_host='gitlab.example'": new(gitlabCfg("EXAMPLE_TOKEN", "gitlab.example")),
		"[gitlab_sync]\ntoken='secret'":                                         nil,
		"[gitlab_sync]\ntoken_host='https://bad'":                               nil,
	} {
		t.Run(body, func(t *testing.T) {
			home := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(body), 0o600))
			got, err := config.ReadDaemonConfigForHome(home)
			if want == nil {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, *want, got.GitLabSync)
		})
	}
}
