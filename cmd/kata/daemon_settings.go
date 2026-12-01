package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
	"go.kenn.io/kit/atomicfile"
)

type daemonSettings struct {
	mu        sync.Mutex
	config    config.DaemonConfig
	storageID string
	restart   func() error
}

func (s *daemonSettings) Status(context.Context) (api.DaemonSettings, error) {
	b := s.config.Backup
	if b.Dir != "" && b.Interval == "" {
		b.Interval = "24h"
	}
	return api.DaemonSettings{Timezone: s.config.Timezone, Backup: api.DaemonBackupSettings{Dir: b.Dir, Interval: b.Interval, Retain: b.Retain}, BackupLocked: s.backupLocked(), CanChange: s.restart != nil}, nil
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

func (s *daemonSettings) Save(ctx context.Context, input api.DaemonSettingsInput) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.restart == nil {
		return errors.New("this server cannot restart itself")
	}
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
			if !slices.Contains([]string{"1h", "6h", "12h", "24h", "168h", s.config.Backup.Interval}, b.Interval) {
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
	latest, latestExists, err := readDaemonConfig(path)
	if err != nil {
		return err
	}
	if latestExists != existed || !bytes.Equal(latest, original) {
		return errors.New("configuration changed while saving; try again")
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	if err = atomicfile.WriteFile(path, proposed, atomicfile.WithPreserveMode(), atomicfile.WithFollowLink()); err != nil {
		return err
	}
	restore := func() error {
		if existed {
			return atomicfile.WriteFile(path, original, atomicfile.WithPreserveMode(), atomicfile.WithFollowLink())
		}
		return os.Remove(path)
	}
	if _, err = config.ReadDaemonConfig(); err == nil {
		err = s.restart()
	}
	if err != nil {
		return errors.Join(err, restore())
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
		if err := toml.NewEncoder(&encoded).Encode(fields); err != nil {
			return nil, err
		}
	}
	var target []string
	if input.Backup != nil {
		target = []string{"backup"}
	}
	rewrittenText, inserted, err := rewriteTOMLKeys(data, target, encoded.Bytes(), func(path []string, _ *unstable.Node) bool {
		return input.Timezone != nil && slices.Equal(path, []string{"timezone"}) || input.Backup != nil && len(path) > 0 && path[0] == "backup"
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
		if err := toml.NewEncoder(&out).Encode(fields); err != nil {
			return nil, err
		}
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
