package syncapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/projectapi"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/githubsync"
	"go.kenn.io/kata/internal/issuesync"
)

const defaultGitHubSyncIntervalSeconds = 300
const issueSyncProviderGitHub = "github"

func registerIssueSyncHandlers(humaAPI huma.API, cfg httpd.Config) {
	huma.Register(humaAPI, huma.Operation{
		OperationID: "importGitHubProject",
		Method:      "POST",
		Path:        "/api/v1/ui/github-import",
	}, func(ctx context.Context, in *api.ImportGitHubProjectRequest) (*api.InitProjectResponse, error) {
		actor, err := projectapi.ProjectMutationActor(ctx, in.Body.Actor)
		if err != nil {
			return nil, err
		}
		parts := strings.Split(in.Body.Repository, "/")
		if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
			return nil, api.NewError(http.StatusBadRequest, "validation", "type a repository as owner/repo", "", nil)
		}
		request := &api.EnableIssueSyncRequest{}
		request.Body.Config = api.JSONMap{"owner": strings.TrimSpace(parts[0]), "repo": strings.TrimSpace(parts[1])}
		params, err := githubSyncEnableParams(ctx, cfg, request, db.IssueSyncBinding{}, db.ErrNotFound)
		if err != nil {
			return nil, err
		}
		ghConfig, err := githubsync.DecodeConfig(params.Config)
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		projectRequest := &api.InitProjectRequest{}
		projectRequest.Body.Name = ghConfig.DisplayName()
		out, mutation, created, initErr := projectapi.InitProject(ctx, cfg.DB, projectRequest, actor)
		if err := projectapi.FinishProjectInit(cfg, mutation, initErr); err != nil {
			return nil, err
		}
		params.ProjectID = out.Project.ID
		existing, err := cfg.DB.IssueSyncBindingByProjectProvider(ctx, params.ProjectID, issueSyncProviderGitHub)
		if err == nil {
			if err := githubImportBindingError(existing, params.SourceKey); err != nil {
				return nil, err
			}
			if !existing.Enabled {
				storedConfig, decodeErr := githubsync.DecodeConfig(existing.Config)
				if decodeErr != nil || storedConfig.Host != "github.com" || (storedConfig.StatusSync != "" && storedConfig.StatusSync != "one-way") {
					return nil, api.NewError(http.StatusConflict, "issue_sync_project_bound", "project already has a different GitHub sync configuration", "", nil)
				}
				params.Config = existing.Config
				params.IntervalSeconds = existing.IntervalSeconds
				params.ExpectedBinding = &db.IssueSyncBindingPrecondition{ID: existing.ID, Config: existing.Config, IntervalSeconds: existing.IntervalSeconds}
				if _, err := upsertAndWakeIssueSync(ctx, cfg, issueSyncProviderGitHub, params); err != nil {
					return nil, err
				}
			}
			status, statusErr := cfg.DB.IssueSyncStatusByBinding(ctx, existing.ID)
			if statusErr != nil {
				return nil, issueSyncStorageError(statusErr, issueSyncProviderGitHub)
			}
			if status.SyncStartedAt == nil && status.LastErrorAt != nil && (status.LastSuccessAt == nil || status.LastErrorAt.After(*status.LastSuccessAt)) {
				if runErr := retryGitHubImport(ctx, cfg, existing.ID); runErr != nil && !errors.Is(runErr, db.ErrIssueSyncAlreadyRunning) && !issuesync.IsBlockedStatusWarning(runErr) {
					return nil, api.NewError(http.StatusBadRequest, "validation", runErr.Error(), "", nil)
				}
			}
		} else if !errors.Is(err, db.ErrNotFound) {
			return nil, issueSyncStorageError(err, issueSyncProviderGitHub)
		} else {
			binding, err := upsertIssueSync(ctx, cfg, issueSyncProviderGitHub, params)
			if err != nil {
				return nil, err
			}
			if _, runErr := githubSyncRunner(cfg).RunOnce(ctx, binding.ID); runErr != nil && !errors.Is(runErr, db.ErrIssueSyncAlreadyRunning) && !issuesync.IsBlockedStatusWarning(runErr) {
				return nil, api.NewError(http.StatusBadRequest, "validation", runErr.Error(), "", nil)
			}
		}
		resp := &api.InitProjectResponse{}
		resp.Body.ProjectResolveBody = *out
		resp.Body.Created = created
		return resp, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "enableIssueSync",
		Method:      "POST",
		Path:        "/api/v1/projects/{project_id}/issue-sync/{provider}/enable",
	}, func(ctx context.Context, in *api.EnableIssueSyncRequest) (*api.IssueSyncResponse, error) {
		if err := httpd.EnsureAttributedWriteAllowed(ctx); err != nil {
			return nil, err
		}
		provider, err := validateIssueSyncProvider(in.Provider)
		if err != nil {
			return nil, err
		}
		if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		params, err := issueSyncEnableParams(ctx, cfg, provider, in)
		if err != nil {
			return nil, err
		}
		binding, err := upsertAndWakeIssueSync(ctx, cfg, provider, params)
		if err != nil {
			return nil, err
		}
		status, err := cfg.DB.IssueSyncStatusByBinding(ctx, binding.ID)
		if err != nil {
			return nil, issueSyncStorageError(err, provider)
		}
		body, err := issueSyncBody(&binding, status)
		if err != nil {
			return nil, err
		}
		if err := issueSyncStatusSummary(ctx, cfg.DB, binding, &body.Status); err != nil {
			return nil, err
		}
		return &api.IssueSyncResponse{Body: body}, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "disableIssueSync",
		Method:      "POST",
		Path:        "/api/v1/projects/{project_id}/issue-sync/{provider}/disable",
	}, func(ctx context.Context, in *api.DisableIssueSyncRequest) (*api.IssueSyncResponse, error) {
		if err := httpd.EnsureAttributedWriteAllowed(ctx); err != nil {
			return nil, err
		}
		provider, err := validateIssueSyncProvider(in.Provider)
		if err != nil {
			return nil, err
		}
		if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		binding, err := cfg.DB.IssueSyncBindingByProjectProvider(ctx, in.ProjectID, provider)
		if err != nil {
			return nil, issueSyncStorageError(err, provider)
		}
		binding, err = cfg.DB.DisableIssueSyncBindingByID(ctx, binding.ID)
		if err != nil {
			return nil, issueSyncStorageError(err, provider)
		}
		status, err := cfg.DB.IssueSyncStatusByBinding(ctx, binding.ID)
		if err != nil {
			return nil, issueSyncStorageError(err, provider)
		}
		body, err := issueSyncBody(&binding, status)
		if err != nil {
			return nil, err
		}
		if err := issueSyncStatusSummary(ctx, cfg.DB, binding, &body.Status); err != nil {
			return nil, err
		}
		return &api.IssueSyncResponse{Body: body}, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "getIssueSyncStatus",
		Method:      "GET",
		Path:        "/api/v1/projects/{project_id}/issue-sync/{provider}/status",
	}, func(ctx context.Context, in *api.IssueSyncStatusRequest) (*api.IssueSyncResponse, error) {
		provider, err := validateIssueSyncProvider(in.Provider)
		if err != nil {
			return nil, err
		}
		if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		binding, err := cfg.DB.IssueSyncBindingByProjectProvider(ctx, in.ProjectID, provider)
		if errors.Is(err, db.ErrNotFound) {
			return &api.IssueSyncResponse{Body: api.IssueSyncBody{
				Status: api.IssueSyncStatusOut{
					ProjectID:  in.ProjectID,
					Provider:   provider,
					StatusSync: "one-way",
					Enabled:    false,
					State:      "not_enabled",
				},
			}}, nil
		}
		if err != nil {
			return nil, issueSyncStorageError(err, provider)
		}
		status, err := cfg.DB.IssueSyncStatusByBinding(ctx, binding.ID)
		if err != nil {
			return nil, issueSyncStorageError(err, provider)
		}
		body, err := issueSyncBody(&binding, status)
		if err != nil {
			return nil, err
		}
		if body.Status.State == "running" && status.SyncStartedAt != nil {
			tracker := cfg.GitHubSyncProgress
			switch provider {
			case issueSyncProviderNotion:
				tracker = cfg.NotionSyncProgress
			case issueSyncProviderTodoist:
				tracker = cfg.TodoistSyncProgress
			case issueSyncProviderPlane:
				tracker = cfg.PlaneSyncProgress
			case issueSyncProviderLinear:
				tracker = cfg.LinearSyncProgress
			case issueSyncProviderTwenty:
				tracker = cfg.TwentySyncProgress
			case issueSyncProviderTickTick:
				tracker = cfg.TickTickSyncProgress
			case issueSyncProviderGitLab:
				tracker = cfg.GitLabSyncProgress
			}
			if progress := tracker.Snapshot(binding.ID, *status.SyncStartedAt); progress != nil {
				body.Status.Progress = &api.IssueSyncProgressOut{Phase: progress.Phase, Completed: progress.Completed, Total: progress.Total, StartedAt: progress.StartedAt, UpdatedAt: progress.UpdatedAt}
			}
		}
		if err := issueSyncStatusSummary(ctx, cfg.DB, binding, &body.Status); err != nil {
			return nil, err
		}
		return &api.IssueSyncResponse{Body: body}, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "runIssueSyncOnce",
		Method:      "POST",
		Path:        "/api/v1/projects/{project_id}/issue-sync/{provider}/once",
	}, func(ctx context.Context, in *api.RunIssueSyncOnceRequest) (*api.RunIssueSyncOnceResponse, error) {
		if err := httpd.EnsureAttributedWriteAllowed(ctx); err != nil {
			return nil, err
		}
		provider, err := validateIssueSyncProvider(in.Provider)
		if err != nil {
			return nil, err
		}
		if _, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		binding, err := cfg.DB.IssueSyncBindingByProjectProvider(ctx, in.ProjectID, provider)
		if errors.Is(err, db.ErrNotFound) {
			return nil, api.NewError(http.StatusBadRequest, "validation", "issue sync is not enabled for this project", "", nil)
		}
		if err != nil {
			return nil, issueSyncStorageError(err, provider)
		}
		if !binding.Enabled {
			return nil, api.NewError(http.StatusBadRequest, "validation", "issue sync is disabled for this project", "", nil)
		}
		var runner httpd.GitHubSyncRunner
		switch provider {
		case issueSyncProviderNotion:
			runner = notionSyncRunner(cfg)
		case issueSyncProviderTodoist:
			runner = todoistSyncRunner(cfg)
		case issueSyncProviderPlane:
			runner = planeSyncRunner(cfg)
		case issueSyncProviderLinear:
			runner = linearSyncRunner(cfg)
		case issueSyncProviderTwenty:
			runner = twentySyncRunner(cfg)
		case issueSyncProviderTickTick:
			runner = tickTickSyncRunner(cfg)
		case issueSyncProviderGitLab:
			runner = gitlabSyncRunner(cfg)
		default:
			runner = githubSyncRunner(cfg)
		}
		result, err := runner.RunOnce(ctx, binding.ID)
		// The scheduler may have skipped this binding while the manual run held it.
		wakeIssueSync(cfg, provider)
		if err != nil && !issuesync.IsBlockedStatusWarning(err) {
			return nil, issueSyncRunError(err)
		}
		summary := issueSyncStatusOut(result.Status, result.Binding.Provider, result.Binding.Enabled)
		if err := issueSyncStatusSummary(ctx, cfg.DB, result.Binding, &summary); err != nil {
			return nil, err
		}
		bindingOut, err := issueSyncBindingOut(result.Binding)
		if err != nil {
			return nil, err
		}
		return &api.RunIssueSyncOnceResponse{Body: api.RunIssueSyncOnceResponseBody{
			Binding:       new(bindingOut),
			Status:        summary,
			StatusUpdated: result.StatusUpdated,
			Import:        result.Import,
		}}, nil
	})
}

// githubImportBindingError refuses an existing binding that cannot take an import.
func githubImportBindingError(existing db.IssueSyncBinding, sourceKey string) error {
	message := ""
	switch {
	case existing.SourceKey != sourceKey:
		message = "project already syncs with a different GitHub repository"
	case db.IssueSyncLinkOnly(existing.Config):
		message = "GitHub sync on this project is link-only, so it cannot import this repository's issues"
	default:
		return nil
	}
	return api.NewError(http.StatusConflict, "issue_sync_project_bound", message, "", nil)
}

// retryGitHubImport wakes the scheduler, which may have skipped the binding while the retry held it.
func retryGitHubImport(ctx context.Context, cfg httpd.Config, bindingID int64) error {
	_, err := githubSyncRunner(cfg).RunOnce(ctx, bindingID)
	wakeIssueSync(cfg, issueSyncProviderGitHub)
	return err
}

func upsertIssueSync(ctx context.Context, cfg httpd.Config, provider string, params db.UpsertIssueSyncBindingParams) (db.IssueSyncBinding, error) {
	binding, err := cfg.DB.UpsertIssueSyncBinding(ctx, params)
	if err != nil {
		return db.IssueSyncBinding{}, issueSyncStorageError(err, provider)
	}
	return binding, nil
}

func upsertAndWakeIssueSync(ctx context.Context, cfg httpd.Config, provider string, params db.UpsertIssueSyncBindingParams) (db.IssueSyncBinding, error) {
	binding, err := upsertIssueSync(ctx, cfg, provider, params)
	if err != nil {
		return db.IssueSyncBinding{}, err
	}
	wakeIssueSync(cfg, provider)
	return binding, nil
}

func wakeIssueSync(cfg httpd.Config, provider string) {
	wake := cfg.GitHubSyncWake
	switch provider {
	case issueSyncProviderNotion:
		wake = cfg.NotionSyncWake
	case issueSyncProviderTodoist:
		wake = cfg.TodoistSyncWake
	case issueSyncProviderPlane:
		wake = cfg.PlaneSyncWake
	case issueSyncProviderLinear:
		wake = cfg.LinearSyncWake
	case issueSyncProviderTwenty:
		wake = cfg.TwentySyncWake
	case issueSyncProviderTickTick:
		wake = cfg.TickTickSyncWake
	case issueSyncProviderGitLab:
		wake = cfg.GitLabSyncWake
	}
	if wake != nil {
		wake()
	}
}

func validateIssueSyncProvider(provider string) (string, error) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		return "", api.NewError(http.StatusBadRequest, "validation", "issue sync provider is required", "", nil)
	}
	if provider != issueSyncProviderGitHub && provider != issueSyncProviderNotion && provider != issueSyncProviderPlane && provider != issueSyncProviderLinear && provider != issueSyncProviderTwenty && provider != issueSyncProviderTodoist && provider != issueSyncProviderTickTick && provider != issueSyncProviderGitLab {
		return "", api.NewError(http.StatusBadRequest, "validation", fmt.Sprintf("issue sync provider %q is not supported", provider), "", nil)
	}
	return provider, nil
}

func issueSyncEnableParams(ctx context.Context, cfg httpd.Config, provider string, in *api.EnableIssueSyncRequest) (db.UpsertIssueSyncBindingParams, error) {
	existing, existingErr := cfg.DB.IssueSyncBindingByProjectProvider(ctx, in.ProjectID, provider)
	if existingErr != nil && !errors.Is(existingErr, db.ErrNotFound) {
		return db.UpsertIssueSyncBindingParams{}, issueSyncStorageError(existingErr, provider)
	}
	linkOnly := db.IssueSyncLinkOnly(existing.Config)
	if requested := in.Body.LinkOnly; requested != nil {
		if existingErr == nil && *requested != linkOnly {
			message := db.IssueSyncLabel(provider) + " sync on this project imports tasks and cannot switch to link-only."
			if linkOnly {
				message = db.IssueSyncLabel(provider) + " sync on this project is link-only and cannot start importing tasks."
			}
			return db.UpsertIssueSyncBindingParams{}, api.NewError(http.StatusBadRequest, "validation", message, "", nil)
		}
		linkOnly = *requested
	}
	if linkOnly {
		if provider == "gitlab" {
			return db.UpsertIssueSyncBindingParams{}, api.NewError(http.StatusBadRequest, "validation", "GitLab sync does not support link-only.", "", nil)
		}
		if in.Body.StatusSync != nil && *in.Body.StatusSync != "two-way" {
			return db.UpsertIssueSyncBindingParams{}, api.NewError(http.StatusBadRequest, "validation", "Link-only sync is always two-way and cannot be set to one-way.", "", nil)
		}
		in.Body.StatusSync = new("two-way")
	}
	params, err := providerEnableParams(ctx, cfg, provider, in, existing, existingErr)
	if err == nil && linkOnly {
		params.Config, err = db.WithIssueSyncLinkOnly(params.Config)
	}
	return params, err
}

func providerEnableParams(ctx context.Context, cfg httpd.Config, provider string, in *api.EnableIssueSyncRequest, existing db.IssueSyncBinding, existingErr error) (db.UpsertIssueSyncBindingParams, error) {
	switch provider {
	case issueSyncProviderGitHub:
		return githubSyncEnableParams(ctx, cfg, in, existing, existingErr)
	case issueSyncProviderNotion:
		return notionSyncEnableParams(ctx, cfg, in, existing, existingErr)
	case issueSyncProviderTodoist:
		return todoistSyncEnableParams(ctx, cfg, in, existing, existingErr)
	case issueSyncProviderPlane:
		return planeSyncEnableParams(ctx, cfg, in, existing, existingErr)
	case issueSyncProviderLinear:
		return linearSyncEnableParams(ctx, cfg, in, existing, existingErr)
	case issueSyncProviderTwenty:
		return twentySyncEnableParams(ctx, cfg, in, existing, existingErr)
	case issueSyncProviderTickTick:
		return tickTickSyncEnableParams(ctx, cfg, in, existing, existingErr)
	case issueSyncProviderGitLab:
		return gitlabSyncEnableParams(ctx, cfg, in, existing, existingErr)
	default:
		return db.UpsertIssueSyncBindingParams{}, api.NewError(http.StatusBadRequest, "validation", fmt.Sprintf("issue sync provider %q is not supported", provider), "", nil)
	}
}

func githubSyncEnableParams(ctx context.Context, cfg httpd.Config, in *api.EnableIssueSyncRequest, existing db.IssueSyncBinding, existingErr error) (db.UpsertIssueSyncBindingParams, error) {
	host := strings.ToLower(strings.TrimSpace(issueSyncConfigString(in.Body.Config, "host")))
	if host == "" {
		host = "github.com"
	}
	owner := strings.TrimSpace(issueSyncConfigString(in.Body.Config, "owner"))
	repoName := strings.TrimSpace(issueSyncConfigString(in.Body.Config, "repo"))
	if owner == "" || repoName == "" {
		return db.UpsertIssueSyncBindingParams{}, api.NewError(http.StatusBadRequest, "validation", "GitHub owner and repo are required", "", nil)
	}
	intervalSeconds, err := githubSyncIntervalSeconds(in.Body.IntervalSeconds, in.Body.Interval)
	if err != nil {
		return db.UpsertIssueSyncBindingParams{}, err
	}
	statusSync := ""
	titlePrefixDefault := true
	var previous *githubsync.Config
	expected := &db.IssueSyncBindingPrecondition{}
	if existingErr == nil {
		decoded, err := githubsync.DecodeConfig(existing.Config)
		if err != nil {
			return db.UpsertIssueSyncBindingParams{}, api.NewError(http.StatusBadRequest, "validation", "stored GitHub config is invalid", "", nil)
		}
		previous = &decoded
		statusSync = decoded.StatusSync
		titlePrefixDefault = decoded.UseTitlePrefix()
		expected = &db.IssueSyncBindingPrecondition{ID: existing.ID, Config: existing.Config, IntervalSeconds: existing.IntervalSeconds}
	}
	statusSync, err = issueSyncMode(in.Body.StatusSync, statusSync)
	if err != nil {
		return db.UpsertIssueSyncBindingParams{}, err
	}
	titlePrefix, err := issueSyncConfigBool(in.Body.Config, "title_prefix", titlePrefixDefault)
	if err != nil {
		return db.UpsertIssueSyncBindingParams{}, err
	}
	since := ""
	if value, ok := in.Body.Config["since"]; ok {
		switch v := value.(type) {
		case nil:
		case string:
			since = v
		default:
			return db.UpsertIssueSyncBindingParams{}, api.NewError(http.StatusBadRequest, "validation", "GitHub sync since must be a string", "", nil)
		}
	} else if previous != nil {
		since = previous.Since
	}
	cutoff, err := githubsync.ParseSince(since)
	if err != nil {
		return db.UpsertIssueSyncBindingParams{}, api.NewError(http.StatusBadRequest, "validation", err.Error(), "", nil)
	}
	if cutoff != nil {
		since = cutoff.Format(time.RFC3339)
	} else {
		since = ""
	}
	fetched, err := githubSyncFetcher(cfg).Repository(ctx, host, owner, repoName)
	if err != nil {
		return db.UpsertIssueSyncBindingParams{}, api.NewError(http.StatusBadRequest, "validation", err.Error(), "", nil)
	}
	if strings.TrimSpace(fetched.NodeID) == "" {
		return db.UpsertIssueSyncBindingParams{}, api.NewError(http.StatusBadRequest, "validation", "GitHub repository node_id is required", "", nil)
	}
	if strings.TrimSpace(fetched.FullName) != "" {
		canonicalOwner, canonicalRepo, ok := strings.Cut(fetched.FullName, "/")
		if !ok || strings.TrimSpace(canonicalOwner) == "" || strings.TrimSpace(canonicalRepo) == "" {
			return db.UpsertIssueSyncBindingParams{}, api.NewError(http.StatusBadRequest, "validation", "GitHub repository full_name is invalid", "", nil)
		}
		owner = canonicalOwner
		repoName = canonicalRepo
	}
	ghConfig := githubsync.Config{
		StatusSync:  statusSync,
		Since:       since,
		Host:        host,
		Owner:       owner,
		Repo:        repoName,
		RepoID:      fetched.ID,
		TitlePrefix: &titlePrefix,
	}
	if previous != nil && previous.Host == host {
		ghConfig.ParentLinksVersion = previous.ParentLinksVersion
	}
	configJSON, err := githubsync.EncodeConfig(ghConfig)
	if err != nil {
		return db.UpsertIssueSyncBindingParams{}, api.NewError(http.StatusBadRequest, "validation", err.Error(), "", nil)
	}
	return db.UpsertIssueSyncBindingParams{
		ProjectID:       in.ProjectID,
		Provider:        issueSyncProviderGitHub,
		SourceKey:       "github:" + fetched.NodeID,
		RemoteID:        fetched.NodeID,
		DisplayName:     ghConfig.DisplayName(),
		ExpectedBinding: expected,
		Config:          configJSON,
		IntervalSeconds: intervalSeconds,
	}, nil
}

func issueSyncConfigString(config map[string]any, key string) string {
	if config == nil {
		return ""
	}
	switch v := config[key].(type) {
	case string:
		return v
	default:
		return ""
	}
}

func issueSyncConfigBool(config map[string]any, key string, defaultValue bool) (bool, error) {
	if config == nil {
		return defaultValue, nil
	}
	v, ok := config[key]
	if !ok || v == nil {
		return defaultValue, nil
	}
	b, ok := v.(bool)
	if !ok {
		return false, api.NewError(http.StatusBadRequest, "validation", "GitHub sync title_prefix must be a boolean", "", nil)
	}
	return b, nil
}

func githubSyncIntervalSeconds(intervalSeconds int, interval string) (int, error) {
	if strings.TrimSpace(interval) == "" {
		if intervalSeconds > 0 {
			return intervalSeconds, nil
		}
		return defaultGitHubSyncIntervalSeconds, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(interval))
	if err != nil {
		seconds, atoiErr := strconv.Atoi(strings.TrimSpace(interval))
		if atoiErr != nil {
			return 0, api.NewError(http.StatusBadRequest, "validation", fmt.Sprintf("invalid GitHub sync interval %q", interval), "", nil)
		}
		d = time.Duration(seconds) * time.Second
	}
	if d <= 0 {
		return defaultGitHubSyncIntervalSeconds, nil
	}
	return int(d.Round(time.Second) / time.Second), nil
}

func githubSyncFetcher(cfg httpd.Config) githubsync.Fetcher {
	if cfg.GitHubSyncFetcher != nil {
		return cfg.GitHubSyncFetcher
	}
	factory := cfg.GitHubSyncFetcherFactory
	if factory == nil {
		factory = defaultGitHubSyncHTTPFetcher
	}
	return factory(cfg.GitHubSyncConfig)
}

func defaultGitHubSyncHTTPFetcher(cfg config.GitHubSyncConfig) githubsync.Fetcher {
	return githubsync.NewHTTPFetcher(githubsync.HTTPFetcherConfig{
		CredentialResolver: githubsync.NewCredentialResolver(cfg, nil),
	})
}

func githubSyncRunner(cfg httpd.Config) httpd.GitHubSyncRunner {
	factory := cfg.GitHubSyncRunnerFactory
	if factory == nil {
		factory = httpd.NewDefaultGitHubSyncRunner
	}
	return factory(httpd.GitHubSyncRunnerConfig{
		Progress:  cfg.GitHubSyncProgress,
		Store:     cfg.DB,
		Fetcher:   githubSyncFetcher(cfg),
		EventSink: githubSyncEventSink(cfg),
		Logger:    cfg.Logger,
	})
}

func githubSyncEventSink(cfg httpd.Config) func(context.Context, int64, []db.Event) error {
	return func(_ context.Context, projectID int64, events []db.Event) error {
		cfg.Publish().Events(projectID, events)
		return nil
	}
}

func issueSyncStorageError(err error, provider string) error {
	if pending, ok := errors.AsType[*db.IssuePublicationPendingError](err); ok {
		return httpd.IssuePublicationPendingError(pending)
	}
	if errors.Is(err, db.ErrIssueSyncBindingChanged) {
		return api.NewError(http.StatusConflict, "issue_sync_binding_changed", "issue sync binding changed during validation; retry enable", "", nil)
	}
	if errors.Is(err, db.ErrNotFound) {
		return api.NewError(http.StatusNotFound, "issue_sync_not_found", "issue sync binding not found", "", nil)
	}
	if errors.Is(err, db.ErrIssueSyncNotEnabled) {
		return api.NewError(http.StatusBadRequest, "validation", "issue sync is not enabled for this project", "", nil)
	}
	if errors.Is(err, db.ErrIssueSyncFederationBinding) {
		name := "GitHub"
		switch provider {
		case issueSyncProviderNotion:
			name = "Notion"
		case issueSyncProviderTodoist:
			name = "Todoist"
		case issueSyncProviderPlane:
			name = "Plane"
		case issueSyncProviderLinear:
			name = "Linear"
		case issueSyncProviderTwenty:
			name = "Twenty"
		case issueSyncProviderTickTick:
			name = "TickTick"
		case issueSyncProviderGitLab:
			name = "GitLab"
		}
		return api.NewError(http.StatusConflict, "issue_sync_federation_conflict",
			fmt.Sprintf("project is a federation spoke; enable %s sync on the hub project so federation can replicate %s issues to spokes", name, name), "", nil)
	}
	if errors.Is(err, db.ErrIssueSyncProjectAlreadyBound) || errors.Is(err, db.ErrIssueSyncSourceInUse) {
		return api.NewError(http.StatusConflict, "issue_sync_project_bound", err.Error(), "", nil)
	}
	if errors.Is(err, db.ErrImportValidation) {
		return api.NewError(http.StatusBadRequest, "validation", err.Error(), "", nil)
	}
	return httpd.InternalAPIError(err)
}

func issueSyncRunError(err error) error {
	if errors.Is(err, db.ErrIssueSyncAlreadyRunning) {
		return api.NewError(http.StatusConflict, "issue_sync_already_running", "issue sync is already running for this project", "", nil)
	}
	if errors.Is(err, db.ErrNotFound) || errors.Is(err, db.ErrIssueSyncNotEnabled) {
		return api.NewError(http.StatusBadRequest, "validation", "issue sync is not enabled for this project", "", nil)
	}
	if errors.Is(err, db.ErrImportValidation) {
		return api.NewError(http.StatusBadRequest, "validation", err.Error(), "", nil)
	}
	return httpd.InternalAPIError(err)
}

func issueSyncBody(binding *db.IssueSyncBinding, status db.IssueSyncStatus) (api.IssueSyncBody, error) {
	bindingOut, err := issueSyncBindingOut(*binding)
	if err != nil {
		return api.IssueSyncBody{}, err
	}
	return api.IssueSyncBody{
		Binding: new(bindingOut),
		Status:  issueSyncStatusOut(status, binding.Provider, binding.Enabled),
	}, nil
}

func issueSyncBindingOut(binding db.IssueSyncBinding) (api.IssueSyncBindingOut, error) {
	public, err := db.PublicIssueSyncConfig(binding.Config)
	if err != nil {
		return api.IssueSyncBindingOut{}, api.NewError(http.StatusInternalServerError, "internal", "issue sync binding config is invalid", "", nil)
	}
	config, err := api.DecodeJSONMap(public)
	if err != nil {
		return api.IssueSyncBindingOut{}, api.NewError(http.StatusInternalServerError, "internal", "issue sync binding config is invalid", "", nil)
	}
	return api.IssueSyncBindingOut{
		ID:              binding.ID,
		ProjectID:       binding.ProjectID,
		Provider:        binding.Provider,
		SourceKey:       binding.SourceKey,
		RemoteID:        binding.RemoteID,
		DisplayName:     binding.DisplayName,
		Config:          config,
		Enabled:         binding.Enabled,
		IntervalSeconds: binding.IntervalSeconds,
		LastCursorAt:    binding.LastCursorAt,
		CreatedAt:       binding.CreatedAt,
		UpdatedAt:       binding.UpdatedAt,
	}, nil
}

func issueSyncStatusOut(status db.IssueSyncStatus, provider string, enabled bool) api.IssueSyncStatusOut {
	state := "disabled"
	if enabled {
		state = "enabled"
		if status.SyncStartedAt != nil {
			state = "running"
		}
	}
	return api.IssueSyncStatusOut{
		BindingID:     status.BindingID,
		ProjectID:     status.ProjectID,
		Provider:      provider,
		Enabled:       enabled,
		State:         state,
		SyncStartedAt: status.SyncStartedAt,
		LastAttemptAt: status.LastAttemptAt,
		LastSuccessAt: status.LastSuccessAt,
		LastErrorAt:   status.LastErrorAt,
		LastError:     status.LastError,
		LastCreated:   status.LastCreated,
		LastUpdated:   status.LastUpdated,
		LastUnchanged: status.LastUnchanged,
		LastComments:  status.LastComments,
	}
}

func issueSyncMode(requested *string, saved string) (string, error) {
	if requested == nil {
		return saved, nil
	}
	if *requested != "one-way" && *requested != "two-way" {
		return "", api.NewError(http.StatusBadRequest, "validation", "status_sync must be one-way or two-way", "", nil)
	}
	return *requested, nil
}

func issueSyncStatusSummary(ctx context.Context, store db.Storage, binding db.IssueSyncBinding, status *api.IssueSyncStatusOut) error {
	mode, err := db.IssueStatusMode(binding.Config)
	if err != nil {
		return httpd.InternalAPIError(err)
	}
	status.StatusSync = mode
	if reader, ok := store.(db.IssuePublicationStore); ok {
		pending, readErr := reader.PendingIssuePublication(ctx, binding.ProjectID)
		if readErr != nil {
			return issueSyncStorageError(readErr, binding.Provider)
		}
		if pending != nil {
			status.PendingPublication = &api.PendingIssuePublicationOut{AttemptUID: pending.AttemptUID, Provider: pending.Provider, IssueUID: pending.IssueUID, Phase: pending.Phase}
		}
	}
	if reader, ok := store.(db.IssueStatusSummaryReader); ok {
		status.PendingCount, err = reader.CountPendingIssueStatuses(ctx, binding.ID)
		if err != nil {
			return issueSyncStorageError(err, binding.Provider)
		}
	}
	return nil
}
