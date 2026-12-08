package main

import (
	"path/filepath"
	"strings"
)

// selectedVerificationHint keeps explicit actor, daemon and workspace
// selections on suggested kata commands, so copying one reaches the same
// project and records the same actor in the audit log.
func selectedVerificationHint(hint string) string {
	var selectors []string
	if flags.As != "" {
		selectors = append(selectors, "--as", verificationHintQuote(flags.As))
	}
	if flags.Daemon != "" {
		selectors = append(selectors, "--daemon", verificationHintQuote(flags.Daemon))
	}
	if flags.Workspace != "" {
		workspace := flags.Workspace
		if absolute, err := filepath.Abs(workspace); err == nil {
			workspace = absolute
		}
		selectors = append(selectors, "--workspace", verificationHintQuote(workspace))
	}
	if len(selectors) == 0 {
		return hint
	}
	prefix := "kata " + strings.Join(selectors, " ") + " "
	lines := strings.Split(hint, "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "kata ") && !strings.HasPrefix(line, prefix) {
			lines[i] = prefix + strings.TrimPrefix(line, "kata ")
		}
	}
	return strings.Join(lines, "\n")
}

func verificationHintQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}
