// Package jsonlog writes size-limited rotating JSONL streams.
package jsonlog

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"go.kenn.io/kit/atomicfile"
)

// Appender writes complete JSONL records and retries failed opens on append.
// Unlike hooks.runsAppender, it reports append/rotation errors to health and
// repairs interrupted tails. Hooks retain their silent best-effort writes and
// private diagnostic locking; sharing a core must first reconcile those contracts.
type Appender struct {
	mu      sync.Mutex
	path    string
	maxSize int64
	keep    int
	file    *os.File
	size    int64
}

// Open creates the directory and opens a cron decision stream.
func Open(path string, maxSize int64, keep int) (*Appender, error) {
	if maxSize <= 0 || keep < 1 {
		return nil, fmt.Errorf("jsonlog appender: maxSize=%d keep=%d invalid", maxSize, keep)
	}
	a := &Appender{path: path, maxSize: maxSize, keep: keep}
	if err := a.openActive(); err != nil {
		return nil, err
	}
	return a, nil
}

func (a *Appender) openActive() error {
	if err := os.MkdirAll(filepath.Dir(a.path), 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(a.path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600) //nolint:gosec // daemon-controlled log path
	if err != nil {
		return err
	}
	size, err := terminateTail(file)
	if err != nil {
		_ = file.Close()
		return err
	}
	a.file, a.size = file, size
	return nil
}

// terminateTail ends an interrupted final record so the next append starts a
// new line. Readers skip the interrupted line if it is malformed.
func terminateTail(file *os.File) (int64, error) {
	info, err := file.Stat()
	if err != nil || info.Size() == 0 {
		return 0, err
	}
	last := make([]byte, 1)
	if _, err := file.ReadAt(last, info.Size()-1); err != nil {
		return 0, err
	}
	if last[0] == '\n' {
		return info.Size(), nil
	}
	n, err := file.Write([]byte{'\n'})
	return info.Size() + int64(n), err
}

// Append reports I/O failures without changing committed dispatch accounting.
// A rotation error can follow a complete write; an error does not imply loss.
func (a *Appender) Append(_ context.Context, value any) error {
	line, err := json.Marshal(value)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.file == nil {
		if err := a.openActive(); err != nil {
			return err
		}
	}
	if err := a.writeLocked(line); err != nil {
		return err
	}
	if a.size >= a.maxSize {
		return a.rotateLocked()
	}
	return nil
}

// writeLocked drops the handle after a failed write so the next append
// reopens it and terminates any partial record before writing.
func (a *Appender) writeLocked(line []byte) error {
	n, err := a.file.Write(line)
	a.size += int64(n)
	if err != nil {
		_ = a.file.Close()
		a.file = nil
	}
	return err
}

// rotateLocked leaves a nil handle on failure so the next append reopens it.
func (a *Appender) rotateLocked() error {
	err := a.file.Close()
	a.file = nil
	if err != nil {
		return err
	}
	if _, _, err := ShiftRotated(a.path, a.keep); err != nil {
		return err
	}
	if err := atomicfile.Replace(a.path, a.path+".1"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return a.openActive()
}

// ShiftRotated removes the oldest numbered file and shifts the remaining
// files up one number. On failure it returns the source and destination paths;
// destination is empty for a removal. Missing files are ignored.
func ShiftRotated(path string, keep int) (from, to string, err error) {
	for i := keep; i >= 1; i-- {
		from = fmt.Sprintf("%s.%d", path, i)
		to = ""
		if i == keep {
			err = os.Remove(from)
		} else {
			to = fmt.Sprintf("%s.%d", path, i+1)
			err = atomicfile.Replace(from, to)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return from, to, err
		}
	}
	return "", "", nil
}

// Close releases the current handle after its sweeper has stopped.
// It does not disable Append: a later append reopens the stream, just as it
// does after an I/O failure. Callers own stopping writes before cleanup.
func (a *Appender) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.file == nil {
		return nil
	}
	err := a.file.Close()
	a.file = nil
	return err
}
