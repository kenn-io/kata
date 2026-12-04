package config

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// HasGitignoreEntry reports whether the file contains an exact entry.
func HasGitignoreEntry(data []byte, entry string) bool {
	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.TrimSpace(line) == entry {
			return true
		}
	}
	return false
}

func lastGitignoreEntry(data []byte, entry string) bool {
	found := false
	for line := range strings.SplitSeq(string(data), "\n") {
		if line == entry {
			found = true
		} else if pattern, ok := strings.CutPrefix(line, "!"); ok {
			pattern = strings.TrimPrefix(pattern, "/")
			for strings.HasPrefix(pattern, "**/") {
				pattern = strings.TrimPrefix(pattern, "**/")
			}
			matches, err := path.Match(pattern, entry)
			// Git supports POSIX classes that path.Match does not.
			if matches || err != nil || strings.Contains(pattern, "[[:") {
				found = false
			}
		}
	}
	return found
}

// EnsureGitignoreEntry appends a single line to <dir>/.gitignore if the entry
// is absent or followed by a matching negation. It creates the file if absent and returns
// whether the file changed.
func EnsureGitignoreEntry(dir, entry string) (bool, error) {
	path := filepath.Join(dir, ".gitignore")
	existing, err := os.ReadFile(path) //nolint:gosec
	switch {
	case err == nil:
		if lastGitignoreEntry(existing, entry) {
			return false, nil
		}
		// Preserve trailing-newline convention: if the file ends without
		// a newline, add one before appending so we don't merge our line
		// into theirs.
		var prefix string
		if len(existing) > 0 && existing[len(existing)-1] != '\n' {
			prefix = "\n"
		}
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644) //nolint:gosec // .gitignore is world-readable by convention; mode is unused by O_APPEND on existing files but golangci-lint flags it
		if err != nil {
			return false, err
		}
		defer func() { _ = f.Close() }()
		if _, err := f.WriteString(prefix + entry + "\n"); err != nil {
			return false, err
		}
		return true, nil
	case errors.Is(err, os.ErrNotExist):
		if err := os.WriteFile(path, []byte(entry+"\n"), 0o644); err != nil { //nolint:gosec
			return false, err
		}
		return true, nil
	default:
		return false, err
	}
}
