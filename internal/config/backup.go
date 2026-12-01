package config

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// BackupConfig enables daemon-owned JSONL snapshots with time or count retention.
// An empty section disables scheduling. Dir enables 24h/720h defaults.
type BackupConfig struct {
	Dir      string `toml:"dir"`
	Interval string `toml:"interval"`
	Retain   string `toml:"retain"`
}

// Durations validates an enabled schedule or rejects partial configuration.
func (c BackupConfig) Durations() (interval, retain time.Duration, keep int, err error) {
	if strings.TrimSpace(c.Dir) == "" {
		if c.Interval != "" || c.Retain != "" {
			return 0, 0, 0, fmt.Errorf("backup.dir is required when interval or retain is configured")
		}
		return 0, 0, 0, nil
	}
	interval, retain = 24*time.Hour, 30*24*time.Hour
	for name, raw := range map[string]string{"interval": c.Interval, "retain": c.Retain} {
		if raw == "" {
			continue
		}
		if name == "retain" {
			if count, parseErr := strconv.Atoi(strings.TrimSpace(raw)); parseErr == nil {
				if count <= 0 {
					return 0, 0, 0, fmt.Errorf("backup.retain must be a positive duration or count")
				}
				retain, keep = 0, count
				continue
			}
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
	return interval, retain, keep, nil
}
