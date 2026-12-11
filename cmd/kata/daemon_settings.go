package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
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
	"go.kenn.io/kata/internal/docbank"
	"go.kenn.io/kit/safefileio"
)

// daemonSettings saves the default time zone and backup schedule to
// config.toml and applies them to the running daemon. It also connects a
// Docbank by running `kata docbank setup`.
type daemonSettings struct {
	mu          sync.Mutex
	config      config.DaemonConfig
	storageID   string
	zone        atomic.Pointer[string]
	backups     func(config.BackupConfig) error
	backupError func() string
	// startHelper runs a kata command that outlives this daemon's restart; nil
	// when the daemon can't restart itself.
	startHelper func(exited func(err error, output string), args ...string) error
	// generation names the daemon process that asked to connect, so a restart
	// leaves other daemons in the home alone.
	generation        string
	docbankConnecting bool
	docbankError      string
}

func newDaemonSettings(cfg config.DaemonConfig, storageID string, backups func(config.BackupConfig) error) *daemonSettings {
	s := &daemonSettings{config: cfg, storageID: storageID, backups: backups}
	s.zone.Store(&cfg.Timezone)
	return s
}

// Timezone is the default time zone the daemon applies now.
func (s *daemonSettings) Timezone() string { return *s.zone.Load() }

func (s *daemonSettings) Status(ctx context.Context) (api.DaemonSettings, error) {
	s.mu.Lock()
	status := s.statusLocked()
	s.mu.Unlock()
	addLocalDocbank(ctx, &status.Docbank)
	return status, nil
}

// addLocalDocbank names the vault of the Docbank on this machine when none is
// connected, and withdraws CanConnect where setup would refuse to restart the
// daemon because a service manager owns it. Looking for Docbank can wait, so
// call it without s.mu.
func addLocalDocbank(ctx context.Context, status *api.DaemonDocbankSettings) {
	if status.CanConnect && requireUnmanagedCurrentDaemon(ctx) != nil {
		status.CanConnect = false
	}
	if !status.Connected && localDocbank.Found(ctx) {
		// Found stays true for a Docbank on PATH when the home can't be resolved; leave the vault out.
		if home, err := docbank.LocalHome(); err == nil {
			status.Vault = home
		}
	}
}

// connectDocbankLocked runs the setup command, which checks Docbank, writes
// the config, and restarts the daemon.
func (s *daemonSettings) connectDocbankLocked() {
	if s.docbankConnecting || s.config.Docbank.Enabled() {
		return
	}
	s.startDocbankHelperLocked(s.docbankSetupExited, "docbank", "setup", "--yes")
}

// startDocbankHelperLocked marks the connection as running and shows a helper
// that can't start as the error.
func (s *daemonSettings) startDocbankHelperLocked(exited func(error, string), args ...string) {
	s.docbankConnecting, s.docbankError = true, ""
	if err := s.startHelper(exited, args...); err != nil {
		slog.Warn("docbank helper failed", "args", args, "err", err)
		s.docbankConnecting, s.docbankError = false, err.Error()
	}
}

func (s *daemonSettings) docbankSetupExited(err error, output string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		// Setup restarts this daemon whenever it writes the section. Still being
		// here means the section was already there, so restart to load it.
		s.startDocbankHelperLocked(s.docbankRestartExited, "daemon", "restart", "--generation", s.generation)
		return
	}
	s.docbankConnecting, s.docbankError = false, helperError(err, output)
}

func (s *daemonSettings) docbankRestartExited(err error, output string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.docbankConnecting = false
	if err != nil {
		s.docbankError = helperError(err, output)
	}
}

// helperError is the command's last output line, which is its error.
func helperError(err error, output string) string {
	slog.Warn("docbank helper failed", "err", err, "output", output)
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if line := strings.TrimPrefix(strings.TrimSpace(lines[len(lines)-1]), "kata: "); line != "" {
		return line
	}
	return err.Error()
}

func (s *daemonSettings) statusLocked() api.DaemonSettings {
	b := s.config.Backup
	if b.Dir != "" && b.Interval == "" {
		b.Interval = "24h"
	}
	status := api.DaemonSettings{Timezone: s.config.Timezone, Backup: api.DaemonBackupSettings{Dir: b.Dir, Interval: b.Interval, Retain: b.Retain}, BackupLocked: s.backupLocked(), Docbank: api.DaemonDocbankSettings{Connected: s.config.Docbank.Enabled(), CanConnect: s.startHelper != nil, Connecting: s.docbankConnecting, Error: s.docbankError}}
	if s.backupError != nil {
		status.Backup.Error = s.backupError()
	}
	return status
}

func (s *daemonSettings) applyLocked(cfg config.DaemonConfig, input api.DaemonSettingsInput) error {
	if input.Backup != nil {
		if err := s.backups(cfg.Backup); err != nil {
			return settingsValidationError("backup.dir", err.Error())
		}
		s.config.Backup = cfg.Backup
	}
	if input.Timezone != nil {
		s.config.Timezone = cfg.Timezone
		s.zone.Store(&cfg.Timezone)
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
// daemon can't apply the result, it restores the file. A Docbank connection
// starts after any other settings are saved.
func (s *daemonSettings) Save(ctx context.Context, input api.DaemonSettingsInput) (api.DaemonSettings, error) {
	status, err := s.save(input)
	if err != nil {
		return api.DaemonSettings{}, err
	}
	addLocalDocbank(ctx, &status.Docbank)
	return status, nil
}

func (s *daemonSettings) save(input api.DaemonSettingsInput) (api.DaemonSettings, error) {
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
		err = s.applyLocked(*next, input)
	}
	if err != nil {
		_, restoreErr := restoreConfigSnapshot(path, original, existed, proposed)
		return api.DaemonSettings{}, errors.Join(err, restoreErr)
	}
	if input.ConnectDocbank {
		s.connectDocbankLocked()
	}
	return s.statusLocked(), nil
}

func (s *daemonSettings) validate(input api.DaemonSettingsInput) error {
	if input.ConnectDocbank && s.startHelper == nil {
		return settingsValidationError("connect_docbank", "this daemon can't restart itself; run `kata docbank setup`")
	}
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
	unknownInline := false
	rewritten, inserted, err := rewriteTOMLKeys(data, target, lines.Bytes(), func(path []string, node *unstable.Node) bool {
		if input.Timezone != nil && slices.Equal(path, []string{"timezone"}) {
			return true
		}
		// An inline backup table goes whole; the lines below replace it.
		if b != nil && slices.Equal(path, []string{"backup"}) && node.Value().Kind == unstable.InlineTable {
			children := node.Value().Children()
			for children.Next() {
				key := localTOMLKey(children.Node())
				if len(key) != 1 || !slices.Contains(backupKeys, key[0]) {
					unknownInline = true
				}
			}
		}
		return b != nil && (slices.Equal(path, []string{"backup"}) || len(path) == 2 && path[0] == "backup" && slices.Contains(backupKeys, path[1]))
	})
	if err != nil {
		return nil, err
	}
	if unknownInline {
		return nil, settingsValidationError("backup", "inline backup settings contain unknown fields")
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
