package config

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// BackupConfig enables daemon-owned JSONL snapshots with time or count retention.
// An empty directory disables scheduling. Dir enables 24h/720h defaults.
type BackupConfig struct {
	Dir      string `toml:"dir"`
	Interval string `toml:"interval"`
	Retain   string `toml:"retain"`
}

// Durations validates the schedule, including settings saved while disabled.
func (c BackupConfig) Durations() (interval, retain time.Duration, keep int, err error) {
	disabled := strings.TrimSpace(c.Dir) == ""
	interval, retain = 24*time.Hour, 30*24*time.Hour
	for name, raw := range map[string]string{"interval": c.Interval, "retain": c.Retain} {
		if raw == "" {
			continue
		}
		if count, parseErr := strconv.Atoi(strings.TrimSpace(raw)); name == "retain" && parseErr == nil && count > 0 {
			retain, keep = 0, count
			continue
		}
		duration, parseErr := time.ParseDuration(strings.TrimSpace(raw))
		if parseErr != nil || duration <= 0 {
			if name == "retain" {
				return 0, 0, 0, fmt.Errorf("backup.retain must be a positive duration or count")
			}
			return 0, 0, 0, fmt.Errorf("backup.%s must be a positive duration", name)
		}
		if name == "interval" {
			interval = duration
		} else {
			retain = duration
		}
	}
	if disabled {
		return 0, 0, 0, nil
	}
	return interval, retain, keep, nil
}
