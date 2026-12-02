package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kit/safefileio"
)

// daemonSettings saves the default time zone and backup schedule to
// config.toml and applies them to the running daemon.
type daemonSettings struct {
	mu          sync.Mutex
	config      config.DaemonConfig
	storageID   string
	zone        atomic.Pointer[string]
	backups     func(config.BackupConfig) error
	recurrences func(string) error
}

func newDaemonSettings(cfg config.DaemonConfig, storageID string, backups func(config.BackupConfig) error) *daemonSettings {
	s := &daemonSettings{config: cfg, storageID: storageID, backups: backups}
	s.zone.Store(&cfg.Timezone)
	return s
}

// Timezone is the default time zone the daemon applies now.
func (s *daemonSettings) Timezone() string { return *s.zone.Load() }

func (s *daemonSettings) Status(context.Context) (api.DaemonSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.statusLocked(), nil
}

func (s *daemonSettings) statusLocked() api.DaemonSettings {
	b := s.config.Backup
	if b.Dir != "" && b.Interval == "" {
		b.Interval = "24h"
	}
	return api.DaemonSettings{Timezone: s.config.Timezone, Backup: api.DaemonBackupSettings{Dir: b.Dir, Interval: b.Interval, Retain: b.Retain}, BackupLocked: s.backupLocked()}
}

// Reload applies config.toml as it is now; `kata daemon reload` calls it.
func (s *daemonSettings) Reload() error {
	cfg, err := config.ReadDaemonConfig()
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.applyLocked(*cfg)
}

func (s *daemonSettings) applyLocked(cfg config.DaemonConfig) error {
	if err := s.backups(cfg.Backup); err != nil {
		return err
	}
	if s.recurrences != nil && cfg.Timezone != s.config.Timezone {
		if err := s.recurrences(cfg.Timezone); err != nil {
			return errors.Join(err, s.backups(s.config.Backup))
		}
	}
	s.config.Timezone, s.config.Backup = cfg.Timezone, cfg.Backup
	s.zone.Store(&cfg.Timezone)
	return nil
}

func (s *daemonSettings) backupLocked() bool {
	for _, key := range []string{"backup_dir", "backup_interval", "backup_retain"} {
		if strings.HasPrefix(s.config.Sources[key], "KATA_") {
			return true
		}
	}
	return false
}

func settingsValidationError(field, message string) error {
	return api.NewError(422, "validation", message, "", map[string]any{"field": field})
}

// Save validates input, writes it to config.toml, and applies it. When the
// daemon can't apply the result, it restores the file.
func (s *daemonSettings) Save(_ context.Context, input api.DaemonSettingsInput) (api.DaemonSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.validate(input); err != nil {
		return api.DaemonSettings{}, err
	}
	path, err := config.DaemonConfigPath()
	if err != nil {
		return api.DaemonSettings{}, err
	}
	original, existed, err := readDaemonConfig(path)
	if err != nil {
		return api.DaemonSettings{}, err
	}
	proposed, err := rewriteSettingsTOML(original, input)
	if err != nil {
		return api.DaemonSettings{}, err
	}
	if err := writeConfigSnapshot(path, original, existed, proposed); err != nil {
		return api.DaemonSettings{}, err
	}
	next, err := config.ReadDaemonConfig()
	if err == nil {
		err = s.applyLocked(*next)
		if err != nil && input.Backup != nil {
			err = settingsValidationError("backup.dir", err.Error())
		}
	}
	if err != nil {
		_, restoreErr := restoreConfigSnapshot(path, original, existed, proposed)
		return api.DaemonSettings{}, errors.Join(err, restoreErr)
	}
	return s.statusLocked(), nil
}

func (s *daemonSettings) validate(input api.DaemonSettingsInput) error {
	if input.Timezone != nil && *input.Timezone != "" {
		if *input.Timezone == "Local" {
			return settingsValidationError("timezone", "choose an IANA time zone")
		}
		if _, err := time.LoadLocation(*input.Timezone); err != nil {
			return settingsValidationError("timezone", fmt.Sprintf("invalid time zone: %v", err))
		}
	}
	if input.Backup == nil {
		return nil
	}
	if s.backupLocked() {
		return settingsValidationError("backup", "backup settings are set by the server environment")
	}
	b := input.Backup
	if b.Dir == "" {
		return nil
	}
	if !filepath.IsAbs(b.Dir) {
		return settingsValidationError("backup.dir", "backup folder must be absolute")
	}
	if _, _, _, err := (config.BackupConfig{Dir: b.Dir, Interval: b.Interval}).Durations(); err != nil {
		return settingsValidationError("backup.interval", "invalid backup interval")
	}
	if b.Keep != nil && *b.Keep < 1 {
		return settingsValidationError("backup.keep", "keep must be at least 1")
	}
	return checkBackupFolder(filepath.Join(b.Dir, s.storageID))
}

// checkBackupFolder creates the backup folder and writes a file in it, so a
// folder the daemon can't write to is refused before it is saved.
func checkBackupFolder(dir string) error {
	if err := safefileio.EnsurePrivateDir(dir); err != nil {
		return settingsValidationError("backup.dir", fmt.Sprintf("can't use this folder: %v", err))
	}
	probe, err := os.CreateTemp(dir, ".write-check-*")
	if err != nil {
		return settingsValidationError("backup.dir", fmt.Sprintf("can't write to this folder: %v", err))
	}
	_ = probe.Close()
	return os.Remove(probe.Name())
}

// rewriteSettingsTOML replaces the time zone and backup keys input names,
// keeping the rest of the text and its comments.
func rewriteSettingsTOML(data []byte, input api.DaemonSettingsInput) ([]byte, error) {
	bom := []byte{0xef, 0xbb, 0xbf}
	hasBOM := bytes.HasPrefix(data, bom)
	data = bytes.TrimPrefix(data, bom)
	b := input.Backup
	backupKeys := []string{"dir", "interval"}
	if b != nil && (b.Dir == "" || b.Keep != nil) {
		backupKeys = append(backupKeys, "retain")
	}
	var lines bytes.Buffer
	var target []string
	if b != nil && b.Dir != "" {
		target = []string{"backup"}
		fmt.Fprintf(&lines, "dir = %s\ninterval = %s\n", strconv.Quote(b.Dir), strconv.Quote(b.Interval))
		if b.Keep != nil {
			fmt.Fprintf(&lines, "retain = %s\n", strconv.Quote(strconv.Itoa(*b.Keep)))
		} else {
			var current struct {
				Backup config.BackupConfig `toml:"backup"`
			}
			if err := toml.Unmarshal(data, &current); err != nil {
				return nil, err
			}
			parser := unstable.Parser{}
			parser.Reset(data)
			for parser.NextExpression() {
				node := parser.Expression()
				if node.Kind == unstable.KeyValue && slices.Equal(localTOMLKey(node), []string{"backup"}) && node.Value().Kind == unstable.InlineTable && current.Backup.Retain != "" {
					fmt.Fprintf(&lines, "retain = %s\n", strconv.Quote(current.Backup.Retain))
				}
			}
		}
	}
	rewritten, inserted, err := rewriteTOMLKeys(data, target, lines.Bytes(), func(path []string, _ *unstable.Node) bool {
		if input.Timezone != nil && slices.Equal(path, []string{"timezone"}) {
			return true
		}
		// An inline backup table goes whole; the lines below replace it.
		return b != nil && (slices.Equal(path, []string{"backup"}) || len(path) == 2 && path[0] == "backup" && slices.Contains(backupKeys, path[1]))
	})
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if hasBOM {
		out.Write(bom)
	}
	if input.Timezone != nil && *input.Timezone != "" {
		fmt.Fprintf(&out, "timezone = %s\n", strconv.Quote(*input.Timezone))
	}
	out.Write(rewritten)
	if target != nil && !inserted {
		if len(rewritten) > 0 && rewritten[len(rewritten)-1] != '\n' {
			out.WriteByte('\n')
		}
		out.WriteString("[backup]\n")
		out.Write(lines.Bytes())
	}
	return out.Bytes(), nil
}
