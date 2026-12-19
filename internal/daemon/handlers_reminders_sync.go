package daemon

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
	"go.kenn.io/kata/internal/reminderssync"
)

const issueSyncProviderReminders = "reminders"

func remindersSyncValidation(message string) error {
	return api.NewError(http.StatusBadRequest, "validation", message, "", nil)
}

func remindersSyncRemoteError(err error, message string) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return api.NewError(http.StatusGatewayTimeout, "reminders_timeout", context.DeadlineExceeded.Error(), "", nil)
	}
	return remindersSyncValidation(message)
}

// remindersSyncEnableParams validates the daemon allowlist and native list
// before saving a binding. list_name is a one-shot exact-name selector; only
// the opaque list ID is persisted, so a renamed list cannot silently retarget
// an existing binding.
func remindersSyncEnableParams(ctx context.Context, cfg ServerConfig, in *api.EnableIssueSyncRequest) (db.UpsertIssueSyncBindingParams, error) {
	var empty db.UpsertIssueSyncBindingParams
	daemonConfig, err := config.NormalizeRemindersSyncConfig(cfg.RemindersSyncConfig)
	if err != nil {
		return empty, remindersSyncValidation(err.Error())
	}
	if strings.TrimSpace(daemonConfig.HelperPath) == "" {
		return empty, remindersSyncValidation("reminders_sync.helper_path must be configured in the daemon")
	}

	request, err := parseRemindersSyncRequest(in.Body.Config)
	if err != nil {
		return empty, err
	}
	if err := issueSyncEnableAuthority(ctx, cfg.DB, in.ProjectID, issueSyncProviderReminders); err != nil {
		return empty, err
	}

	interval := 300
	expected := &db.IssueSyncBindingPrecondition{}
	var previous *reminderssync.Config
	var existing db.IssueSyncBinding
	existing, existingErr := cfg.DB.IssueSyncBindingByProject(ctx, in.ProjectID)
	if existingErr != nil && !errors.Is(existingErr, db.ErrNotFound) {
		return empty, issueSyncStorageError(existingErr, issueSyncProviderReminders)
	}
	if existingErr == nil {
		if existing.Provider != issueSyncProviderReminders {
			return empty, issueSyncStorageError(db.ErrIssueSyncProjectAlreadyBound, issueSyncProviderReminders)
		}
		decoded, decodeErr := reminderssync.DecodeConfig(existing.Config)
		if decodeErr != nil {
			return empty, remindersSyncValidation("stored Reminders config is invalid")
		}
		previous = &decoded
		interval = existing.IntervalSeconds
		expected = &db.IssueSyncBindingPrecondition{ID: existing.ID, Config: existing.Config, IntervalSeconds: existing.IntervalSeconds}
	}

	listID := request.ListID
	if !request.ListIDSet && previous != nil {
		listID = previous.ListID
	}
	if request.ListIDSet && request.ListNameSet {
		return empty, remindersSyncValidation("provide Reminders list_id or list_name, not both")
	}
	statusSync := ""
	if previous != nil {
		statusSync = previous.StatusSync
	}
	statusSync, err = issueSyncMode(in.Body.StatusSync, statusSync)
	if err != nil {
		return empty, err
	}
	titlePrefix := true
	if previous != nil {
		titlePrefix = previous.UseTitlePrefix()
	}
	if request.TitlePrefix != nil {
		titlePrefix = *request.TitlePrefix
	}
	since := request.Since
	if !request.SinceSet && previous != nil {
		since = previous.Since
	}
	interval, err = issueSyncIntervalSeconds(in.Body, interval, "Reminders")
	if err != nil {
		return empty, err
	}

	if listID != "" && !daemonConfig.RemindersListAllowed(listID) {
		return empty, remindersSyncValidation("the selected Reminders list is not allowed by the daemon")
	}
	fetcher := remindersSyncBaseFetcher(cfg)
	selectionID := listID
	if selectionID == "" {
		// List discovery still runs inside an explicitly allowed list scope;
		// the selected ID is replaced after exact-name resolution.
		if len(daemonConfig.AllowedListIDs) == 0 {
			return empty, remindersSyncValidation("reminders_sync.allowed_list_ids must allow a list before name selection")
		}
		selectionID = daemonConfig.AllowedListIDs[0]
	}
	selection := reminderssync.Config{ListID: selectionID, StatusSync: statusSync, Since: since, TitlePrefix: &titlePrefix}
	session, err := fetcher.ForRun(ctx, selection)
	if err != nil {
		return empty, remindersSyncRemoteError(err, "Reminders helper is unavailable")
	}
	list, err := remindersSyncResolveList(ctx, session, listID, request.ListName, daemonConfig)
	if err != nil {
		return empty, err
	}
	if previous != nil && previous.ListID != list.ID {
		return empty, remindersSyncValidation("Reminders source identity is immutable; use another Kata project")
	}
	if !daemonConfig.RemindersListAllowed(list.ID) {
		return empty, remindersSyncValidation("the selected Reminders list is not allowed by the daemon")
	}
	if statusSync == "two-way" {
		if _, ok := session.(reminderssync.StatusSession); !ok {
			return empty, remindersSyncValidation("Reminders session does not support two-way status sync")
		}
		if !list.CanWrite {
			return empty, remindersSyncValidation("Reminders two-way sync requires write permission for the selected list")
		}
	}

	resolved := reminderssync.Config{ListID: list.ID, StatusSync: statusSync, Since: since, TitlePrefix: &titlePrefix}
	raw, err := reminderssync.EncodeConfig(resolved)
	if err != nil {
		return empty, remindersSyncValidation(err.Error())
	}
	decoded, err := reminderssync.DecodeConfig(raw)
	if err != nil {
		return empty, remindersSyncValidation(err.Error())
	}
	if existingErr == nil && (existing.SourceKey != decoded.SourceKey() || existing.RemoteID != decoded.RemoteID()) {
		return empty, remindersSyncValidation("Reminders source identity is immutable; use another Kata project")
	}
	name := strings.TrimSpace(list.Name)
	if name == "" {
		name = "Reminders list " + list.ID
	}
	return db.UpsertIssueSyncBindingParams{
		ProjectID: in.ProjectID, Provider: issueSyncProviderReminders, SourceKey: decoded.SourceKey(), RemoteID: decoded.RemoteID(),
		DisplayName: name, Config: raw, IntervalSeconds: interval, ExpectedBinding: expected,
	}, nil
}

type remindersSyncRequest struct {
	ListID      string
	ListName    string
	Since       string
	TitlePrefix *bool
	ListIDSet   bool
	ListNameSet bool
	SinceSet    bool
}

func parseRemindersSyncRequest(raw map[string]any) (remindersSyncRequest, error) {
	var request remindersSyncRequest
	for key, value := range raw {
		switch key {
		case "list_id", "list_name", "since":
			text, ok := value.(string)
			if !ok {
				return request, remindersSyncValidation("Reminders " + key + " must be a string")
			}
			switch key {
			case "list_id":
				if strings.TrimSpace(text) == "" {
					return request, remindersSyncValidation("Reminders list_id must be nonempty")
				}
				request.ListID = strings.TrimSpace(text)
				request.ListIDSet = true
			case "list_name":
				if strings.TrimSpace(text) == "" {
					return request, remindersSyncValidation("Reminders list_name must be nonempty")
				}
				request.ListName = text
				request.ListNameSet = true
			case "since":
				request.Since = strings.TrimSpace(text)
				request.SinceSet = true
			}
		case "title_prefix":
			prefix, ok := value.(bool)
			if !ok {
				return request, remindersSyncValidation("Reminders title_prefix must be a boolean")
			}
			request.TitlePrefix = &prefix
		default:
			return request, remindersSyncValidation("unknown Reminders sync config key")
		}
	}
	return request, nil
}

func remindersSyncResolveList(ctx context.Context, session reminderssync.Session, id, name string, daemonConfig config.RemindersSyncConfig) (reminderssync.List, error) {
	if id != "" {
		list, err := session.List(ctx, id)
		if err != nil {
			return reminderssync.List{}, remindersSyncRemoteError(err, "cannot access the selected Reminders list")
		}
		if list.ID != id {
			return reminderssync.List{}, remindersSyncValidation("Reminders list identity does not match")
		}
		if name != "" && list.Name != name {
			return reminderssync.List{}, remindersSyncValidation("Reminders list_name does not match the selected list")
		}
		return list, nil
	}
	if name == "" {
		return reminderssync.List{}, remindersSyncValidation("provide Reminders list_id or list_name")
	}
	lists, err := session.Lists(ctx)
	if err != nil {
		return reminderssync.List{}, remindersSyncRemoteError(err, "cannot list Apple Reminders lists")
	}
	var found reminderssync.List
	for _, list := range lists {
		if !daemonConfig.RemindersListAllowed(list.ID) {
			continue
		}
		if list.Name != name {
			continue
		}
		if found.ID != "" {
			return reminderssync.List{}, remindersSyncValidation("Reminders list_name matches more than one list; use list_id")
		}
		found = list
	}
	if found.ID == "" {
		return reminderssync.List{}, remindersSyncValidation("the selected Reminders list was not found")
	}
	return found, nil
}

func remindersSyncFetcher(cfg ServerConfig) reminderssync.Fetcher {
	base := remindersSyncBaseFetcher(cfg)
	return reminderssync.NewAllowlistFetcher(base, cfg.RemindersSyncConfig.AllowedListIDs)
}

func remindersSyncBaseFetcher(cfg ServerConfig) reminderssync.Fetcher {
	if cfg.RemindersSyncFetcher != nil {
		return cfg.RemindersSyncFetcher
	}
	return reminderssync.NewClient(reminderssync.ClientConfig{HelperPath: cfg.RemindersSyncConfig.HelperPath})
}

func remindersSyncRunner(cfg ServerConfig) *issuesync.Runner {
	return reminderssync.NewRunner(reminderssync.RunnerConfig{
		Store: cfg.DB, Fetcher: remindersSyncFetcher(cfg), Progress: cfg.RemindersSyncProgress,
		EventSink: githubSyncEventSink(cfg), Logger: cfg.Logger,
	})
}
