package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/pelletier/go-toml/v2/unstable"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/backup"
	"go.kenn.io/kata/internal/config"
)

type daemonSettings struct {
	mu           sync.Mutex
	config       config.DaemonConfig
	storageID    string
	restart      func() error
	rollback     func() error
	restartError string
}

func (s *daemonSettings) Status(context.Context) (api.DaemonSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.config.Backup
	if b.Dir != "" && b.Interval == "" {
		b.Interval = "24h"
	}
	return api.DaemonSettings{Timezone: s.config.Timezone, Backup: api.DaemonBackupSettings{Dir: b.Dir, Interval: b.Interval, Retain: b.Retain}, BackupLocked: s.backupLocked(), CanChange: s.restart != nil, RestartError: s.restartError}, nil
}

func (s *daemonSettings) restartExited() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rollback == nil {
		return nil
	}
	restoreErr := s.rollback()
	s.rollback = nil
	s.restartError = "Couldn't restart. Try again."
	if restoreErr != nil {
		s.restartError = "Couldn't restart or restore settings."
	}
	return restoreErr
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

func (s *daemonSettings) Save(ctx context.Context, input api.DaemonSettingsInput) (returnErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.restart == nil {
		return errors.New("this server cannot restart itself")
	}
	if s.rollback != nil {
		return errors.New("a settings restart is already in progress")
	}
	var cleanup func()
	defer func() {
		if returnErr != nil && cleanup != nil {
			cleanup()
		}
	}()
	if input.Timezone != nil && *input.Timezone != "" {
		if *input.Timezone == "Local" {
			return settingsValidationError("timezone", "choose an IANA time zone")
		}
		if _, err := time.LoadLocation(*input.Timezone); err != nil {
			return settingsValidationError("timezone", fmt.Sprintf("invalid time zone: %v", err))
		}
	}
	if input.Backup != nil {
		if s.backupLocked() {
			return settingsValidationError("backup", "backup settings are set by the server environment")
		}
		b := input.Backup
		if b.Dir != "" {
			if !filepath.IsAbs(b.Dir) {
				return settingsValidationError("backup.dir", "backup folder must be absolute")
			}
			if b.Interval == "" || !slices.Contains([]string{"1h", "6h", "12h", "24h", "168h", s.config.Backup.Interval}, b.Interval) {
				return settingsValidationError("backup.interval", "invalid backup interval")
			}
			if b.Keep != nil && *b.Keep < 1 {
				return settingsValidationError("backup.keep", "keep must be at least 1")
			}
			next := config.BackupConfig{Dir: b.Dir, Interval: b.Interval, Retain: s.config.Backup.Retain}
			if b.Keep != nil {
				next.Retain = strconv.Itoa(*b.Keep)
			}
			interval, retain, keep, err := next.Durations()
			if err != nil {
				return err
			}
			var created []string
			for path := filepath.Join(b.Dir, s.storageID); ; path = filepath.Dir(path) {
				if _, err := os.Lstat(path); err == nil {
					break
				} else if !errors.Is(err, os.ErrNotExist) {
					return err
				}
				created = append(created, path)
				if filepath.Dir(path) == path {
					break
				}
			}
			cleanup = func() {
				for _, path := range created {
					_ = os.Remove(path)
				} // Remove only empty folders.
			}
			_, err = backup.New(backup.Settings{Dir: b.Dir, StorageID: s.storageID, Interval: interval, Retain: retain, Keep: keep, Export: func(context.Context, string) error { return nil }})
			if err != nil {
				return settingsValidationError("backup.dir", err.Error())
			}
		}
	}
	path, err := config.DaemonConfigPath()
	if err != nil {
		return err
	}
	original, existed, err := readDaemonConfig(path)
	if err != nil {
		return err
	}
	proposed, err := rewriteSettingsTOML(original, input)
	if err != nil {
		return err
	}
	if err = writeConfigSnapshot(path, original, existed, proposed); err != nil {
		return err
	}
	if _, err = config.ReadDaemonConfig(); err == nil {
		s.restartError = ""
		s.rollback = func() error {
			restored, restoreErr := restoreConfigSnapshot(path, original, existed, proposed)
			if restored && cleanup != nil {
				cleanup()
			}
			return restoreErr
		}
		err = s.restart()
	}
	if err != nil {
		s.rollback = nil
		_, restoreErr := restoreConfigSnapshot(path, original, existed, proposed)
		return errors.Join(err, restoreErr)
	}
	return nil
}

func rewriteSettingsTOML(data []byte, input api.DaemonSettingsInput) ([]byte, error) {
	bom := []byte{0xef, 0xbb, 0xbf}
	hasBOM := bytes.HasPrefix(data, bom)
	if hasBOM {
		data = data[len(bom):]
	}
	var document map[string]any
	if _, err := toml.Decode(string(data), &document); err != nil {
		return nil, err
	}
	if document == nil {
		document = map[string]any{}
	}
	fields, _ := document["backup"].(map[string]any)
	if fields == nil {
		fields = map[string]any{}
	}
	if input.Backup != nil {
		b := input.Backup
		if b.Dir == "" {
			delete(fields, "dir")
			delete(fields, "interval")
			delete(fields, "retain")
		} else {
			fields["dir"] = b.Dir
			fields["interval"] = b.Interval
			if b.Keep != nil {
				fields["retain"] = strconv.Itoa(*b.Keep)
			}
		}
		if len(fields) > 0 {
			document["backup"] = fields
		}
	}
	var encoded bytes.Buffer
	if input.Backup != nil {
		encodedFields := maps.Clone(fields)
		parser := unstable.Parser{}
		parser.Reset(data)
		var table []string
		for parser.NextExpression() {
			node := parser.Expression()
			switch node.Kind {
			case unstable.Table, unstable.ArrayTable:
				table = localTOMLKey(node)
				if len(table) > 1 && table[0] == "backup" {
					delete(encodedFields, table[1])
				}
			case unstable.KeyValue:
				path := append(slices.Clone(table), localTOMLKey(node)...)
				if len(path) > 2 && path[0] == "backup" {
					delete(encodedFields, path[1])
				}
			}
		}
		if err := parser.Error(); err != nil {
			return nil, err
		}
		if err := toml.NewEncoder(&encoded).Encode(encodedFields); err != nil {
			return nil, err
		}
	}
	var target []string
	if input.Backup != nil {
		target = []string{"backup"}
	}
	rewrittenText, inserted, err := rewriteTOMLKeys(data, target, encoded.Bytes(), func(path []string, _ *unstable.Node) bool {
		return input.Timezone != nil && slices.Equal(path, []string{"timezone"}) || input.Backup != nil && len(path) > 0 && len(path) <= 2 && path[0] == "backup"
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
	out.Write(rewrittenText)
	if input.Backup != nil && !inserted && len(fields) > 0 {
		if out.Len() > 0 && out.Bytes()[out.Len()-1] != '\n' {
			out.WriteByte('\n')
		}
		out.WriteString("[backup]\n")
		out.Write(encoded.Bytes())
	}
	if input.Timezone != nil {
		if *input.Timezone == "" {
			delete(document, "timezone")
		} else {
			document["timezone"] = *input.Timezone
		}
	}
	if input.Backup != nil && !inserted && len(fields) == 0 {
		delete(document, "backup")
	}
	var rewritten map[string]any
	if _, err := toml.Decode(strings.TrimPrefix(out.String(), "\ufeff"), &rewritten); err != nil {
		return nil, fmt.Errorf("rewrite config text: %w", err)
	}
	if !reflect.DeepEqual(document, rewritten) {
		return nil, errors.New("cannot rewrite config text without changing other settings")
	}
	return out.Bytes(), nil
}
