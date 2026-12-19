package config

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// RemindersSyncConfig controls the daemon-owned native Apple Reminders
// helper. The allowlist is intentionally explicit: an empty list grants no
// provider access.
type RemindersSyncConfig struct {
	HelperPath     string   `toml:"helper_path"`
	AllowedListIDs []string `toml:"allowed_list_ids"`
}

// NormalizeRemindersSyncConfig validates operator-controlled helper access
// without starting the native process or reading Reminders data.
func NormalizeRemindersSyncConfig(c RemindersSyncConfig) (RemindersSyncConfig, error) {
	c.HelperPath = strings.TrimSpace(c.HelperPath)
	if c.HelperPath != "" {
		if !filepath.IsAbs(c.HelperPath) || !validRemindersConfigText(c.HelperPath) {
			return RemindersSyncConfig{}, fmt.Errorf("reminders_sync.helper_path must be an absolute path")
		}
	}
	ids := make([]string, 0, len(c.AllowedListIDs))
	for _, id := range c.AllowedListIDs {
		if !validRemindersConfigText(id) || strings.TrimSpace(id) != id || id == "" || len(id) > 512 {
			return RemindersSyncConfig{}, fmt.Errorf("reminders_sync.allowed_list_ids contains an invalid list ID")
		}
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	c.AllowedListIDs = ids
	return c, nil
}

// RemindersListAllowed reports whether the daemon explicitly granted the
// selected opaque EventKit list ID to this provider.
func (c RemindersSyncConfig) RemindersListAllowed(id string) bool {
	return slices.Contains(c.AllowedListIDs, id)
}

func validRemindersConfigText(value string) bool {
	return utf8.ValidString(value) && !strings.ContainsRune(value, 0) && strings.IndexFunc(value, unicode.IsControl) < 0
}
