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

	"github.com/gofrs/flock"
	"github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kit/safefileio"
)

// daemonSettings saves the default time zone and backup schedule to
// config.toml and applies them to the running daemon.
type daemonSettings struct {
	mu                sync.Mutex
	zoneMu            sync.RWMutex
	config            config.DaemonConfig
	storageID         string
	zone              atomic.Pointer[string]
	backups           func(config.BackupConfig) error
	backupError       func() string
	recurrences       func(string) error
	notifyRecurrences func()
	notifyPeers       func()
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

func (s *daemonSettings) Reload() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	path, err := config.DaemonConfigPath()
	if err != nil {
		return err
	}
	unlock, err := lockSettingsConfig(path)
	if err != nil {
		return err
	}
	defer unlock()
	cfg, err := config.ReadDaemonConfig()
	if err != nil {
		return err
	}
	return s.applyLocked(*cfg, false)
}

func lockSettingsConfig(path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	lock := flock.New(path + ".lock")
	if err := lock.Lock(); err != nil {
		return nil, err
	}
	return func() { _ = lock.Unlock() }, nil
}

func (s *daemonSettings) statusLocked() api.DaemonSettings {
	b := s.config.Backup
	if b.Dir != "" && b.Interval == "" {
		b.Interval = "24h"
	}
	status := api.DaemonSettings{Timezone: s.config.Timezone, Backup: api.DaemonBackupSettings{Dir: b.Dir, Interval: b.Interval, Retain: b.Retain}, BackupLocked: s.backupLocked()}
	if s.backupError != nil {
		status.Backup.Error = s.backupError()
	}
	return status
}

func (s *daemonSettings) applyLocked(cfg config.DaemonConfig, backupChanged bool) error {
	if err := s.backups(cfg.Backup); err != nil {
		if backupChanged {
			return settingsValidationError("backup.dir", err.Error())
		}
		return err
	}
	zoneChanged := cfg.Timezone != s.config.Timezone
	if zoneChanged {
		s.zoneMu.Lock()
		defer s.zoneMu.Unlock()
	}
	if s.recurrences != nil && zoneChanged {
		if err := s.recurrences(cfg.Timezone); err != nil {
			return errors.Join(err, s.backups(s.config.Backup))
		}
	}
	s.config.Timezone, s.config.Backup = cfg.Timezone, cfg.Backup
	s.zone.Store(&cfg.Timezone)
	if zoneChanged && s.notifyRecurrences != nil {
		s.notifyRecurrences()
	}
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
	if input.Backup != nil {
		input.Backup.Dir = strings.TrimSpace(input.Backup.Dir)
	}
	if err := s.validate(input); err != nil {
		return api.DaemonSettings{}, err
	}
	path, err := config.DaemonConfigPath()
	if err != nil {
		return api.DaemonSettings{}, err
	}
	unlock, err := lockSettingsConfig(path)
	if err != nil {
		return api.DaemonSettings{}, err
	}
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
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
		err = s.applyLocked(*next, input.Backup != nil)
	}
	if err != nil {
		_, restoreErr := restoreConfigSnapshot(path, original, existed, proposed)
		return api.DaemonSettings{}, errors.Join(err, restoreErr)
	}
	unlock()
	unlock = nil
	if s.notifyPeers != nil {
		s.notifyPeers()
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
	if b.Interval != s.config.Backup.Interval && !slices.Contains([]string{"", "1h", "6h", "12h", "24h", "168h"}, b.Interval) {
		return settingsValidationError("backup.interval", "choose 1h, 6h, 12h, 24h, or 168h")
	}
	if b.Keep != nil && *b.Keep < 1 {
		return settingsValidationError("backup.keep", "keep must be at least 1")
	}
	if b.Dir == "" {
		return nil
	}
	if !filepath.IsAbs(b.Dir) {
		return settingsValidationError("backup.dir", "backup folder must be absolute")
	}
	create := b.Dir != s.config.Backup.Dir
	if err := checkBackupFolder(filepath.Join(b.Dir, s.storageID), create); err != nil {
		return err
	}
	return nil
}

// checkBackupFolder creates the folder when requested and checks that the
// daemon can write to it before saving.
func checkBackupFolder(dir string, create bool) error {
	validate := safefileio.ValidatePrivateDir
	if create {
		validate = safefileio.EnsurePrivateDir
	}
	if err := validate(dir); err != nil {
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
	backupKeys := []string{"dir", "interval", "retain"}
	var lines bytes.Buffer
	var target []string
	if b != nil {
		target = []string{"backup"}
		var current struct {
			Backup config.BackupConfig `toml:"backup"`
		}
		if err := toml.Unmarshal(data, &current); err != nil {
			return nil, err
		}
		interval := b.Interval
		if b.Dir == "" && interval == "" {
			interval = current.Backup.Interval
		}
		encoded, err := toml.Marshal(struct {
			Dir      string `toml:"dir,omitempty"`
			Interval string `toml:"interval,omitempty"`
		}{Dir: b.Dir, Interval: interval})
		if err != nil {
			return nil, err
		}
		lines.Write(encoded)
		if b.Keep != nil {
			fmt.Fprintf(&lines, "retain = %s\n", strconv.Quote(strconv.Itoa(*b.Keep)))
		} else {
			if current.Backup.Retain != "" {
				fmt.Fprintf(&lines, "retain = %s\n", strconv.Quote(current.Backup.Retain))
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
