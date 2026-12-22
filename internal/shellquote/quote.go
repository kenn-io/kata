// Package shellquote renders arguments for suggested commands.
package shellquote

import "strings"

// Quote prefers double quotes that also work in Command Prompt and PowerShell.
// For shell metacharacters it falls back to POSIX single quoting.
func Quote(s string) string {
	needsQuotes := s == ""
	for _, r := range s {
		switch {
		case r == ' ' || r == '\'':
			needsQuotes = true
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', strings.ContainsRune("-_./:=,", r):
			continue
		default:
			return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
		}
	}
	if needsQuotes {
		return `"` + s + `"`
	}
	return s
}
