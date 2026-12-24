package syncapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/gitlabsync"
	"go.kenn.io/kata/internal/issuesync"
)

const issueSyncProviderGitLab = "gitlab"

func gitlabSyncValidation(message string) error {
	return api.NewError(http.StatusBadRequest, "validation", message, "", nil)
}

// gitlabSyncEnableParams resolves the project path to its numeric identity
// through daemon-owned credentials. Omitted options keep the saved binding.
func gitlabSyncEnableParams(ctx context.Context, cfg httpd.Config, in *api.EnableIssueSyncRequest) (db.UpsertIssueSyncBindingParams, error) {
	var empty db.UpsertIssueSyncBindingParams
	for key, value := range in.Body.Config {
		switch key {
		case "host", "project_path":
			if _, ok := value.(string); !ok {
				return empty, gitlabSyncValidation("GitLab " + key + " must be a string")
			}
		case "since":
			if _, ok := value.(string); !ok && value != nil {
				return empty, gitlabSyncValidation("GitLab sync since must be a string")
			}
		case "title_prefix":
			if _, ok := value.(bool); !ok {
				return empty, gitlabSyncValidation("GitLab title_prefix must be a boolean")
			}
		default:
			return empty, gitlabSyncValidation("unknown GitLab sync config key " + key)
		}
	}
	host := strings.ToLower(strings.TrimSpace(issueSyncConfigString(in.Body.Config, "host")))
	path := strings.TrimSpace(issueSyncConfigString(in.Body.Config, "project_path"))
	resolved := gitlabsync.Config{Host: host, ProjectPath: path}
	interval := 300
	expected := &db.IssueSyncBindingPrecondition{}
	existing, err := cfg.DB.IssueSyncBindingByProject(ctx, in.ProjectID)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return empty, issueSyncStorageError(err, issueSyncProviderGitLab)
	}
	var previous *gitlabsync.Config
	if err == nil {
		if existing.Provider != issueSyncProviderGitLab {
			return empty, issueSyncStorageError(db.ErrIssueSyncProjectAlreadyBound, issueSyncProviderGitLab)
		}
		decoded, err := gitlabsync.DecodeConfig(existing.Config)
		if err != nil {
			return empty, gitlabSyncValidation("stored GitLab config is invalid")
		}
		previous = &decoded
		interval = existing.IntervalSeconds
		expected = &db.IssueSyncBindingPrecondition{ID: existing.ID, Config: existing.Config, IntervalSeconds: existing.IntervalSeconds}
		resolved.StatusSync, resolved.Since, resolved.TitlePrefix = decoded.StatusSync, decoded.Since, decoded.TitlePrefix
		if resolved.Host == "" {
			resolved.Host = decoded.Host
		}
		if resolved.ProjectPath == "" {
			resolved.ProjectPath = decoded.ProjectPath
		}
	}
	if resolved.Host == "" {
		resolved.Host = "gitlab.com"
	}
	if resolved.ProjectPath == "" {
		return empty, gitlabSyncValidation("GitLab project_path is required")
	}
	if value, ok := in.Body.Config["since"]; ok {
		resolved.Since, _ = value.(string)
	}
	if cutoff, err := gitlabsync.ParseSince(resolved.Since); err != nil {
		return empty, gitlabSyncValidation(err.Error())
	} else if cutoff != nil {
		resolved.Since = cutoff.Format(time.RFC3339)
	}
	if value, ok := in.Body.Config["title_prefix"].(bool); ok {
		resolved.TitlePrefix = new(value)
	}
	if resolved.StatusSync, err = issueSyncMode(in.Body.StatusSync, resolved.StatusSync); err != nil {
		return empty, err
	}
	if interval, err = issueSyncIntervalSeconds(in.Body, interval, "GitLab"); err != nil {
		return empty, err
	}
	if !gitlabsync.IsTrustedHost(resolved.Host) {
		return empty, gitlabSyncValidation("GitLab host " + resolved.Host + " is not trusted; the daemon must list it in " + gitlabsync.AllowedHostsEnv)
	}
	if resolved.ProjectPath, err = gitlabsync.NormalizeProjectPath(resolved.ProjectPath); err != nil {
		return empty, gitlabSyncValidation(err.Error())
	}
	if err := issueSyncEnableAuthority(ctx, cfg.DB, in.ProjectID, issueSyncProviderGitLab); err != nil {
		return empty, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	lookup := gitlabsync.Binding{Host: resolved.Host, ProjectPath: resolved.ProjectPath}
	if previous != nil && previous.Host == resolved.Host && strings.EqualFold(previous.ProjectPath, resolved.ProjectPath) {
		// Re-enable reads the saved numeric identity, so a later rename or
		// transfer of the path cannot silently rebind another project.
		lookup.ProjectID = previous.ProjectID
	}
	session, err := gitlabSyncFetcher(cfg).ForBinding(ctx, lookup)
	if err != nil {
		return empty, gitlabSyncRemoteError(err)
	}
	project, err := session.Project(ctx)
	if err != nil {
		return empty, gitlabSyncRemoteError(err)
	}
	resolved.ProjectID, resolved.ProjectPath = project.ID, project.PathWithNamespace
	if resolved.StatusSync == "two-way" {
		if _, ok := session.(gitlabsync.StatusSession); !ok {
			return empty, gitlabSyncValidation("GitLab session does not support two-way status sync")
		}
	}
	raw, err := gitlabsync.EncodeConfig(resolved)
	if err != nil {
		return empty, gitlabSyncValidation(err.Error())
	}
	if previous != nil && (existing.SourceKey != resolved.SourceKey() || existing.RemoteID != resolved.RemoteID()) {
		return empty, gitlabSyncValidation("GitLab source identity is immutable; use another Kata project")
	}
	return db.UpsertIssueSyncBindingParams{
		ProjectID: in.ProjectID, Provider: issueSyncProviderGitLab, SourceKey: resolved.SourceKey(), RemoteID: resolved.RemoteID(),
		DisplayName: resolved.DisplayName(), Config: raw, IntervalSeconds: interval, ExpectedBinding: expected,
	}, nil
}

func gitlabSyncRemoteError(err error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return api.NewError(http.StatusGatewayTimeout, "gitlab_timeout", context.DeadlineExceeded.Error(), "", nil)
	}
	return gitlabSyncValidation(err.Error())
}

func gitlabSyncFetcher(cfg httpd.Config) gitlabsync.Fetcher {
	if cfg.GitLabSyncFetcher != nil {
		return cfg.GitLabSyncFetcher
	}
	return defaultGitLabSyncFetcher(cfg.GitLabSyncConfig)
}

func defaultGitLabSyncFetcher(c config.GitLabSyncConfig) gitlabsync.Fetcher {
	return gitlabsync.NewHTTPFetcher(gitlabsync.HTTPFetcherConfig{Credentials: gitlabsync.NewCredentialResolver(c, nil)})
}

func gitlabSyncRunner(cfg httpd.Config) *issuesync.Runner {
	return gitlabsync.NewRunner(gitlabsync.RunnerConfig{Store: cfg.DB, Fetcher: gitlabSyncFetcher(cfg), Progress: cfg.GitLabSyncProgress, EventSink: githubSyncEventSink(cfg), Logger: cfg.Logger})
}
