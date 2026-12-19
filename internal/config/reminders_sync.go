package config

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// RemindersSyncConfig controls access to native Apple Reminders. A nil
// allowlist leaves list selection unrestricted; a non-nil empty list denies
// every list.
type RemindersSyncConfig struct {
	AllowedListIDs []string `toml:"allowed_list_ids"`
}

// NormalizeRemindersSyncConfig validates operator-controlled list access
// without reading Reminders data. It preserves nil versus an explicit empty
// allowlist because those values have different access semantics.
func NormalizeRemindersSyncConfig(c RemindersSyncConfig) (RemindersSyncConfig, error) {
	if c.AllowedListIDs == nil {
		return c, nil
	}
	ids := make([]string, 0, len(c.AllowedListIDs))
	for _, id := range c.AllowedListIDs {
		if !validRemindersConfigText(id) || strings.TrimSpace(id) != id || id == "" || len(id) > 512 {
			return RemindersSyncConfig{}, fmt.Errorf("apple_reminders_sync.allowed_list_ids contains an invalid list ID")
		}
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	c.AllowedListIDs = ids
	return c, nil
}

// RemindersListAllowed reports whether the selected opaque EventKit list ID is
// in scope. A nil allowlist means the daemon did not restrict list selection.
func (c RemindersSyncConfig) RemindersListAllowed(id string) bool {
	if c.AllowedListIDs == nil {
		return true
	}
	return slices.Contains(c.AllowedListIDs, id)
}

func validRemindersConfigText(value string) bool {
	return utf8.ValidString(value) && !strings.ContainsRune(value, 0) && strings.IndexFunc(value, unicode.IsControl) < 0
}
