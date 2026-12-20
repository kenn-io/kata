package daemon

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
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/githubsync"
	"go.kenn.io/kata/internal/issuesync"
)

const defaultGitHubSyncIntervalSeconds = 300
const issueSyncProviderGitHub = "github"

// resolveGitHubBrowserBinding verifies the host even for legacy unqualified keys.
func resolveGitHubBrowserBinding(ctx context.Context, store db.Storage, projectID int64, key, host string) (db.IssueSyncBinding, error) {
	binding, err := resolveIssueSyncBinding(ctx, store, projectID, issueSyncProviderGitHub, "")
	original := err
	if ambiguous, ok := errors.AsType[*api.APIError](err); ok && ambiguous.Code == "issue_sync_source_ambiguous" {
		binding, err = store.IssueSyncBindingBySource(ctx, projectID, issueSyncProviderGitHub, key)
		if errors.Is(err, db.ErrNotFound) {
			return binding, original
		}
	}
	if err != nil {
		return binding, err
	}
	stored, decodeErr := githubsync.DecodeConfig(binding.Config)
	if decodeErr != nil || stored.Host != host {
		if original != nil {
			return binding, original
		}
		return binding, api.NewError(http.StatusConflict, "issue_sync_project_bound", "project already has a different GitHub sync configuration", "", nil)
	}
	return binding, nil
}

func registerIssueSyncHandlers(humaAPI huma.API, cfg ServerConfig) {
	huma.Register(humaAPI, huma.Operation{
		OperationID: "importGitHubProject",
		Method:      "POST",
		Path:        "/api/v1/ui/github-import",
	}, func(ctx context.Context, in *api.ImportGitHubProjectRequest) (*api.InitProjectResponse, error) {
		actor, err := projectMutationActor(ctx, in.Body.Actor)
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
			return nil, internalAPIError(err)
		}
		projectRequest := &api.InitProjectRequest{}
		projectRequest.Body.Name = ghConfig.DisplayName()
		out, mutation, created, initErr := initProject(ctx, cfg.DB, projectRequest, actor)
		if err := finishProjectInit(cfg, mutation, initErr); err != nil {
			return nil, err
		}
		params.ProjectID = out.Project.ID
		existing, err := resolveGitHubBrowserBinding(ctx, cfg.DB, params.ProjectID, params.SourceKey, ghConfig.Host)
		if err == nil {
			if existing.SourceKey != params.SourceKey {
				return nil, api.NewError(http.StatusConflict, "issue_sync_project_bound", "project already syncs with a different GitHub repository", "", nil)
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
				if _, runErr := githubSyncRunner(cfg).RunOnce(ctx, existing.ID); runErr != nil && !errors.Is(runErr, db.ErrIssueSyncAlreadyRunning) && !issuesync.IsBlockedStatusWarning(runErr) {
					return nil, api.NewError(http.StatusBadRequest, "validation", runErr.Error(), "", nil)
				}
			}
		} else if !errors.Is(err, db.ErrNotFound) {
			if ambiguous, ok := errors.AsType[*api.APIError](err); ok && ambiguous.Code == "issue_sync_source_ambiguous" {
				return nil, api.NewError(http.StatusConflict, ambiguous.Code, "This project has multiple GitHub sources. Use the CLI or HTTP API to select a source.", "", ambiguous.Data)
			}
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
		if err := ensureAttributedWriteAllowed(ctx); err != nil {
			return nil, err
		}
		provider, err := validateIssueSyncProvider(in.Provider)
		if err != nil {
			return nil, err
		}
		if _, err := activeProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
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
		if err := ensureAttributedWriteAllowed(ctx); err != nil {
			return nil, err
		}
		provider, err := validateIssueSyncProvider(in.Provider)
		if err != nil {
			return nil, err
		}
		if _, err := activeProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		binding, err := resolveIssueSyncBinding(ctx, cfg.DB, in.ProjectID, provider, in.SourceKey)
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
		if _, err := activeProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		binding, err := resolveIssueSyncBinding(ctx, cfg.DB, in.ProjectID, provider, in.SourceKey)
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
		if err := ensureAttributedWriteAllowed(ctx); err != nil {
			return nil, err
		}
		provider, err := validateIssueSyncProvider(in.Provider)
		if err != nil {
			return nil, err
		}
		if _, err := activeProjectByID(ctx, cfg.DB, in.ProjectID); err != nil {
			return nil, err
		}
		binding, err := resolveIssueSyncBinding(ctx, cfg.DB, in.ProjectID, provider, in.SourceKey)
		if errors.Is(err, db.ErrNotFound) {
			return nil, api.NewError(http.StatusBadRequest, "validation", "issue sync is not enabled for this project", "", nil)
		}
		if err != nil {
			return nil, issueSyncStorageError(err, provider)
		}
		if !binding.Enabled {
			return nil, api.NewError(http.StatusBadRequest, "validation", "issue sync is disabled for this project", "", nil)
		}
		var runner GitHubSyncRunner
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

func upsertIssueSync(ctx context.Context, cfg ServerConfig, provider string, params db.UpsertIssueSyncBindingParams) (db.IssueSyncBinding, error) {
	binding, err := cfg.DB.UpsertIssueSyncBinding(ctx, params)
	if err != nil {
		if errors.Is(err, db.ErrIssueSyncProjectAlreadyBound) && params.ExpectedBinding != nil && params.ExpectedBinding.ID != 0 {
			return db.IssueSyncBinding{}, api.NewError(http.StatusBadRequest, "validation", err.Error()+"; to bind a different source, pass --add-source", "", nil)
		}
		return db.IssueSyncBinding{}, issueSyncStorageError(err, provider)
	}
	return binding, nil
}

func upsertAndWakeIssueSync(ctx context.Context, cfg ServerConfig, provider string, params db.UpsertIssueSyncBindingParams) (db.IssueSyncBinding, error) {
	binding, err := upsertIssueSync(ctx, cfg, provider, params)
	if err != nil {
		return db.IssueSyncBinding{}, err
	}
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
	return binding, nil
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

// issueSyncEnableParams validates an enable against the source it updates: the
// selected source, the sole source, or none when add_source binds another.
func issueSyncEnableParams(ctx context.Context, cfg ServerConfig, provider string, in *api.EnableIssueSyncRequest) (db.UpsertIssueSyncBindingParams, error) {
	if in.AddSource && in.SourceKey != "" {
		return db.UpsertIssueSyncBindingParams{}, api.NewError(http.StatusBadRequest, "validation", "add_source cannot be combined with source_key", "", nil)
	}
	existing, existingErr := db.IssueSyncBinding{}, error(db.ErrNotFound)
	if !in.AddSource {
		existing, existingErr = resolveIssueSyncBinding(ctx, cfg.DB, in.ProjectID, provider, in.SourceKey)
		if existingErr != nil && !errors.Is(existingErr, db.ErrNotFound) {
			if missing, ok := errors.AsType[*api.APIError](existingErr); ok && missing.Code == "issue_sync_not_found" {
				return db.UpsertIssueSyncBindingParams{}, api.NewError(http.StatusNotFound, missing.Code, missing.Message+"; to bind a new source, omit source_key and use add_source (CLI: --add-source)", "", missing.Data)
			}
			return db.UpsertIssueSyncBindingParams{}, issueSyncStorageError(existingErr, provider)
		}
	}
	var params db.UpsertIssueSyncBindingParams
	var err error
	switch provider {
	case issueSyncProviderGitHub:
		params, err = githubSyncEnableParams(ctx, cfg, in, existing, existingErr)
	case issueSyncProviderNotion:
		params, err = notionSyncEnableParams(ctx, cfg, in, existing, existingErr)
	case issueSyncProviderTodoist:
		params, err = todoistSyncEnableParams(ctx, cfg, in, existing, existingErr)
	case issueSyncProviderPlane:
		params, err = planeSyncEnableParams(ctx, cfg, in, existing, existingErr)
	case issueSyncProviderLinear:
		params, err = linearSyncEnableParams(ctx, cfg, in, existing, existingErr)
	case issueSyncProviderTwenty:
		params, err = twentySyncEnableParams(ctx, cfg, in, existing, existingErr)
	case issueSyncProviderTickTick:
		params, err = tickTickSyncEnableParams(ctx, cfg, in, existing, existingErr)
	case issueSyncProviderGitLab:
		params, err = gitlabSyncEnableParams(ctx, cfg, in, existing, existingErr)
	default:
		return db.UpsertIssueSyncBindingParams{}, api.NewError(http.StatusBadRequest, "validation", fmt.Sprintf("issue sync provider %q is not supported", provider), "", nil)
	}
	if err != nil {
		return db.UpsertIssueSyncBindingParams{}, err
	}
	if in.SourceKey != "" && params.SourceKey != in.SourceKey {
		return db.UpsertIssueSyncBindingParams{}, api.NewError(http.StatusBadRequest, "validation",
			fmt.Sprintf("these settings resolve to source %s, not the selected %s", params.SourceKey, in.SourceKey), "", nil)
	}
	if in.AddSource {
		params.AddSource = true
	}
	return params, nil
}

func githubSyncEnableParams(ctx context.Context, cfg ServerConfig, in *api.EnableIssueSyncRequest, existing db.IssueSyncBinding, existingErr error) (db.UpsertIssueSyncBindingParams, error) {
	host := strings.ToLower(strings.TrimSpace(issueSyncConfigString(in.Body.Config, "host")))
	owner := strings.TrimSpace(issueSyncConfigString(in.Body.Config, "owner"))
	repoName := strings.TrimSpace(issueSyncConfigString(in.Body.Config, "repo"))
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
		if host == "" {
			host = strings.ToLower(strings.TrimSpace(decoded.Host))
		}
		if in.SourceKey != "" && owner == "" && repoName == "" {
			owner, repoName = decoded.Owner, decoded.Repo
		}
		statusSync = decoded.StatusSync
		titlePrefixDefault = decoded.UseTitlePrefix()
		expected = &db.IssueSyncBindingPrecondition{ID: existing.ID, Config: existing.Config, IntervalSeconds: existing.IntervalSeconds}
	}
	if host == "" {
		host = "github.com"
	}
	if previous != nil && host != strings.ToLower(strings.TrimSpace(previous.Host)) {
		return db.UpsertIssueSyncBindingParams{}, api.NewError(http.StatusBadRequest, "validation", "GitHub source host cannot be changed", "", nil)
	}
	if owner == "" || repoName == "" {
		return db.UpsertIssueSyncBindingParams{}, api.NewError(http.StatusBadRequest, "validation", "GitHub owner and repo are required", "", nil)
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
	sourceKey := githubsync.SourceKey(host, fetched.NodeID)
	if previous != nil && existing.RemoteID == fetched.NodeID {
		sourceKey = existing.SourceKey
	} else if in.AddSource {
		legacy, lookupErr := cfg.DB.IssueSyncBindingBySource(ctx, in.ProjectID, issueSyncProviderGitHub, "github:"+fetched.NodeID)
		if lookupErr != nil && !errors.Is(lookupErr, db.ErrNotFound) {
			return db.UpsertIssueSyncBindingParams{}, issueSyncStorageError(lookupErr, issueSyncProviderGitHub)
		}
		if lookupErr == nil {
			stored, decodeErr := githubsync.DecodeConfig(legacy.Config)
			if decodeErr == nil && strings.EqualFold(strings.TrimSpace(stored.Host), host) && legacy.RemoteID == fetched.NodeID {
				sourceKey = legacy.SourceKey
			} else if host == "github.com" {
				return db.UpsertIssueSyncBindingParams{}, api.NewError(http.StatusBadRequest, "validation", "cannot add this github.com source: its key is occupied by a legacy GitHub binding for another host", "", nil)
			}
		}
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
	configJSON, err := githubsync.EncodeConfig(ghConfig)
	if err != nil {
		return db.UpsertIssueSyncBindingParams{}, api.NewError(http.StatusBadRequest, "validation", err.Error(), "", nil)
	}
	return db.UpsertIssueSyncBindingParams{
		ProjectID:       in.ProjectID,
		Provider:        issueSyncProviderGitHub,
		SourceKey:       sourceKey,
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

func githubSyncFetcher(cfg ServerConfig) githubsync.Fetcher {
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

func githubSyncRunner(cfg ServerConfig) GitHubSyncRunner {
	factory := cfg.GitHubSyncRunnerFactory
	if factory == nil {
		factory = NewDefaultGitHubSyncRunner
	}
	return factory(GitHubSyncRunnerConfig{
		Progress:  cfg.GitHubSyncProgress,
		Store:     cfg.DB,
		Fetcher:   githubSyncFetcher(cfg),
		EventSink: githubSyncEventSink(cfg),
		Logger:    cfg.Logger,
	})
}

func githubSyncEventSink(cfg ServerConfig) func(context.Context, int64, []db.Event) error {
	return func(_ context.Context, projectID int64, events []db.Event) error {
		cfg.Publish().Events(projectID, events)
		return nil
	}
}

// resolveIssueSyncBinding picks the source a provider request addresses. A
// source key must match exactly; without one the project's sole source is
// used, and several sources are ambiguous. Disabled sources count.
func resolveIssueSyncBinding(ctx context.Context, store db.Storage, projectID int64, provider, sourceKey string) (db.IssueSyncBinding, error) {
	if sourceKey != "" {
		binding, err := store.IssueSyncBindingBySource(ctx, projectID, provider, sourceKey)
		if err == nil {
			return binding, nil
		}
		if !errors.Is(err, db.ErrNotFound) {
			return db.IssueSyncBinding{}, err
		}
	}
	bindings, err := store.IssueSyncBindingsByProjectProvider(ctx, projectID, provider)
	if err != nil {
		return db.IssueSyncBinding{}, err
	}
	keys := make([]string, 0, len(bindings))
	labels := make([]string, 0, len(bindings))
	for _, binding := range bindings {
		keys = append(keys, binding.SourceKey)
		labels = append(labels, fmt.Sprintf("%s (%s)", binding.SourceKey, binding.DisplayName))
	}
	name := issueSyncProviderName(provider)
	switch {
	case sourceKey != "":
		message := fmt.Sprintf("no %s sync source %s in this project", name, sourceKey)
		if len(labels) > 0 {
			message += "; sources: " + strings.Join(labels, ", ")
		}
		return db.IssueSyncBinding{}, api.NewError(http.StatusNotFound, "issue_sync_not_found", message, "", nil)
	case len(bindings) == 0:
		return db.IssueSyncBinding{}, db.ErrNotFound
	case len(bindings) == 1:
		return bindings[0], nil
	}
	// Older clients print only the message, so it names every source.
	return db.IssueSyncBinding{}, api.NewError(http.StatusConflict, "issue_sync_source_ambiguous",
		fmt.Sprintf("project has %d %s sync sources: %s; select one with source_key (CLI: --source-key; upgrade kata if unavailable)", len(bindings), name, strings.Join(labels, ", ")),
		"", map[string]any{"source_keys": keys})
}

func issueSyncProviderName(provider string) string {
	switch provider {
	case issueSyncProviderNotion:
		return "Notion"
	case issueSyncProviderTodoist:
		return "Todoist"
	case issueSyncProviderPlane:
		return "Plane"
	case issueSyncProviderLinear:
		return "Linear"
	case issueSyncProviderTwenty:
		return "Twenty"
	case issueSyncProviderGitLab:
		return "GitLab"
	case issueSyncProviderTickTick:
		return "TickTick"
	default:
		return "GitHub"
	}
}

func issueSyncStorageError(err error, provider string) error {
	if errors.Is(err, db.ErrIssueSyncSourceExists) {
		return api.NewError(http.StatusBadRequest, "validation", "source already exists; omit add_source and select it with source_key (CLI: --source-key)", "", nil)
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
		name := issueSyncProviderName(provider)
		return api.NewError(http.StatusConflict, "issue_sync_federation_conflict",
			fmt.Sprintf("project is a federation spoke; enable %s sync on the hub project so federation can replicate %s issues to spokes", name, name), "", nil)
	}
	if errors.Is(err, db.ErrIssueSyncProjectAlreadyBound) {
		return api.NewError(http.StatusBadRequest, "validation", err.Error(), "", nil)
	}
	if errors.Is(err, db.ErrImportValidation) {
		return api.NewError(http.StatusBadRequest, "validation", err.Error(), "", nil)
	}
	return internalAPIError(err)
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
	return internalAPIError(err)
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
		return internalAPIError(err)
	}
	status.StatusSync = mode
	if reader, ok := store.(db.IssuePublicationStore); ok {
		pending, readErr := reader.PendingIssuePublication(ctx, binding.ProjectID)
		if readErr != nil {
			return issueSyncStorageError(readErr, binding.Provider)
		}
		if pending != nil {
			status.PendingPublication = &api.PendingIssuePublicationOut{AttemptUID: pending.AttemptUID, Provider: pending.Provider, SourceKey: pending.SourceKey, IssueUID: pending.IssueUID, Phase: pending.Phase}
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
