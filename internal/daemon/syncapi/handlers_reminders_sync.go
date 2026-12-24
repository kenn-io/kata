package syncapi

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
	"go.kenn.io/kata/internal/reminderssync"
)

const issueSyncProviderReminders = "apple-reminders"

type remindersSyncAuthorizer interface {
	AuthorizeAndLists(context.Context) ([]reminderssync.List, error)
}

func remindersSyncValidation(message string) error {
	return api.NewError(http.StatusBadRequest, "validation", message, "", nil)
}

// remindersSyncEnableParams validates the daemon allowlist and native list
// before saving a binding. list_name is a one-shot exact-name selector; only
// the opaque list ID is persisted, so a renamed list cannot silently retarget
// an existing binding.
func remindersSyncEnableParams(ctx context.Context, cfg httpd.Config, in *api.EnableIssueSyncRequest, existing db.IssueSyncBinding, existingErr error) (db.UpsertIssueSyncBindingParams, error) {
	var empty db.UpsertIssueSyncBindingParams
	daemonConfig, err := config.NormalizeRemindersSyncConfig(cfg.RemindersSyncConfig)
	if err != nil {
		return empty, remindersSyncValidation(err.Error())
	}
	request, err := parseRemindersSyncRequest(in.Body.Config)
	if err != nil {
		return empty, err
	}
	if !httpd.OwnerLocalTransport(ctx) || httpd.WebSessionAuthenticated(ctx) {
		return empty, api.NewError(http.StatusForbidden, "forbidden", "Reminders setup requires the local owner transport", "", nil)
	}
	// In identity mode the route requires an attributed writer, so the
	// bootstrap credential cannot enable sync. Keep setup local and exclude
	// scoped credentials, proxy identities and browser sessions.
	principal, _ := httpd.PrincipalFromContext(ctx)
	if !cfg.Auth.RequireTokenIdentity || principal.Kind != httpd.PrincipalDBToken || principal.Scope != nil {
		if err := httpd.EnsureTokenAdminAllowed(ctx); err != nil {
			return empty, err
		}
	}
	if err := issueSyncEnableAuthority(ctx, cfg.DB, in.ProjectID, issueSyncProviderReminders); err != nil {
		return empty, err
	}

	interval := 300
	expected := &db.IssueSyncBindingPrecondition{}
	var previous *reminderssync.Config
	if existingErr == nil {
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
	if previous == nil && !request.ListIDSet && !request.ListNameSet {
		return empty, remindersSyncValidation("Reminders setup requires list_id or list_name")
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

	if daemonConfig.AllowedListIDs != nil && len(daemonConfig.AllowedListIDs) == 0 {
		return empty, remindersSyncValidation("Reminders list access is disabled by the daemon")
	}
	if listID != "" && daemonConfig.AllowedListIDs != nil && !daemonConfig.RemindersListAllowed(listID) {
		return empty, remindersSyncValidation("the selected Reminders list is not allowed by the daemon")
	}
	baseFetcher := remindersSyncBaseFetcher(cfg)
	authorizer, ok := baseFetcher.(remindersSyncAuthorizer)
	if !ok {
		return empty, remindersSyncValidation("Reminders provider does not support local authorization")
	}
	lists, err := authorizer.AuthorizeAndLists(ctx)
	if err != nil {
		return empty, remindersSyncSetupError(err)
	}
	allowed := func(list reminderssync.List) bool {
		return daemonConfig.AllowedListIDs == nil || daemonConfig.RemindersListAllowed(list.ID)
	}
	list, err := remindersSyncSelectList(lists, listID, request.ListName, allowed)
	if err != nil {
		return empty, err
	}
	fetcher := remindersSyncFetcher(cfg)
	selection := reminderssync.Config{ListID: list.ID, StatusSync: statusSync, Since: since, TitlePrefix: &titlePrefix}
	session, err := fetcher.ForRun(ctx, selection)
	if err != nil {
		return empty, remindersSyncSetupError(err)
	}
	if previous != nil && previous.ListID != list.ID {
		return empty, remindersSyncValidation("Reminders source identity is immutable; use another Kata project")
	}
	if statusSync == "two-way" {
		if _, ok := session.(reminderssync.StatusSession); !ok {
			return empty, remindersSyncValidation("Reminders session does not support two-way status sync")
		}
		if !list.CanWrite {
			return empty, remindersSyncValidation("Reminders two-way sync requires write permission for the selected list")
		}
	}

	raw, err := reminderssync.EncodeConfig(selection)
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
				if err := reminderssync.ValidateID(request.ListID); err != nil {
					return request, remindersSyncValidation(err.Error())
				}
				request.ListIDSet = true
			case "list_name":
				if strings.TrimSpace(text) == "" {
					return request, remindersSyncValidation("Reminders list_name must be nonempty")
				}
				request.ListName = text
				request.ListNameSet = true
			case "since":
				if _, err := reminderssync.ParseSince(text); err != nil {
					return request, remindersSyncValidation(err.Error())
				}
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

func remindersSyncSelectList(lists []reminderssync.List, id, name string, allowed func(reminderssync.List) bool) (reminderssync.List, error) {
	if id != "" {
		for _, list := range lists {
			if list.ID != id || !allowed(list) {
				continue
			}
			if name != "" && list.Name != name {
				return reminderssync.List{}, remindersSyncValidation("Reminders list_name does not match the selected list")
			}
			return list, nil
		}
		return reminderssync.List{}, remindersSyncValidation("the selected Reminders list was not found")
	}
	if name == "" {
		return reminderssync.List{}, remindersSyncValidation("provide Reminders list_id or list_name")
	}
	var found reminderssync.List
	for _, list := range lists {
		// Apply the daemon grant before comparing names. A denied list must not
		// become observable through exact-name matching or ambiguity errors.
		if !allowed(list) {
			continue
		}
		if list.Name != name {
			continue
		}
		if found.ID != "" {
			return reminderssync.List{}, remindersSyncValidation("Multiple lists match. In Reminders, rename the list so its name is unique and retry, or use list_id.")
		}
		found = list
	}
	if found.ID == "" {
		return reminderssync.List{}, remindersSyncValidation("the selected Reminders list was not found")
	}
	return found, nil
}

func remindersSyncSetupError(err error) error {
	if statusErr := remindersSyncStatusError(err); statusErr != nil && statusErr.HTTPStatus == http.StatusNotImplemented && statusErr.Blocked {
		return api.NewError(http.StatusNotImplemented, "apple_reminders_native_required", "Reminders requires a macOS build of Kata with EventKit enabled.", "", nil)
	}
	if remindersSyncForbidden(err) != nil {
		return api.NewError(http.StatusForbidden, "forbidden", "Allow Reminders access in System Settings > Privacy & Security > Reminders, then retry.", "", nil)
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return api.NewError(http.StatusGatewayTimeout, "apple_reminders_timeout", context.DeadlineExceeded.Error(), "", nil)
	}
	return api.NewError(http.StatusServiceUnavailable, "apple_reminders_unavailable", "Reminders is currently unavailable; retry shortly.", "", nil)
}

func remindersSyncFetcher(cfg httpd.Config) reminderssync.Fetcher {
	base := remindersSyncBaseFetcher(cfg)
	if cfg.RemindersSyncConfig.AllowedListIDs == nil {
		return base
	}
	return reminderssync.NewAllowlistFetcher(base, cfg.RemindersSyncConfig.AllowedListIDs)
}

func remindersSyncBaseFetcher(cfg httpd.Config) reminderssync.Fetcher {
	if cfg.RemindersSyncFetcher != nil {
		return cfg.RemindersSyncFetcher
	}
	return reminderssync.NewClient()
}

func remindersSyncRunner(cfg httpd.Config) *issuesync.Runner {
	return reminderssync.NewRunner(reminderssync.RunnerConfig{
		Store: cfg.DB, Fetcher: remindersSyncFetcher(cfg), Progress: cfg.RemindersSyncProgress,
		EventSink: githubSyncEventSink(cfg), Logger: cfg.Logger,
	})
}
