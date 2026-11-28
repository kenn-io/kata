package main

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"go.kenn.io/kata/internal/config"
)

func runCronLogOnce(ctx context.Context, out, warnings io.Writer, limit int, jobUID, reason string) error {
	dsn, err := config.KataDSN(ctx)
	if err != nil {
		return err
	}
	pg, err := config.KataPostgresStorageConfig(ctx)
	if err != nil {
		return err
	}
	path, err := config.CronDispatchLogPath(config.StorageHash(dsn, pg.Schema))
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	type file struct {
		path       string
		generation int
	}
	var files []file
	for _, entry := range entries {
		name := entry.Name()
		generation := 0
		if name != "dispatch.jsonl" {
			if !strings.HasPrefix(name, "dispatch.jsonl.") {
				continue
			}
			generation, err = strconv.Atoi(strings.TrimPrefix(name, "dispatch.jsonl."))
			if err != nil || generation <= 0 {
				continue
			}
		}
		files = append(files, file{filepath.Join(filepath.Dir(path), name), generation})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].generation > files[j].generation })
	jobUID = strings.ToUpper(strings.TrimSpace(jobUID))
	var matches [][]byte
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		input, err := os.Open(f.path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		reader := bufio.NewReader(input)
		for {
			line, readErr := reader.ReadBytes('\n')
			if len(line) > 0 {
				var record map[string]jsontext.Value
				var version int64
				valid := readErr == nil && json.Unmarshal(line, &record) == nil && json.Unmarshal(record["version"], &version) == nil && version == 1
				if !valid {
					_, _ = fmt.Fprintln(warnings, "warning: skipped invalid or unsupported cron log record")
				} else {
					var skipped struct {
						Count int64 `json:"count"`
					}
					_ = json.Unmarshal(record["skipped"], &skipped)
					if (jobUID == "" || jsonString(record, "job_uid") == jobUID) && (reason == "" || jsonString(record, "reason") == reason || reason == "skipped" && skipped.Count > 0) {
						matches = append(matches, append([]byte(nil), line[:len(line)-1]...))
						if len(matches) > limit {
							matches = matches[1:]
						}
					}
				}
			}
			if readErr != nil {
				if !errors.Is(readErr, io.EOF) {
					_ = input.Close()
					return readErr
				}
				break
			}
		}
		if err := input.Close(); err != nil {
			return err
		}
	}
	for _, line := range matches {
		writeHookLogRecord(out, line)
	}
	return nil
}
