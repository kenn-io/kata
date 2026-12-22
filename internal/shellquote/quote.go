// Package shellquote renders arguments for suggested commands.
package shellquote

import "strings"

// Quote returns s as one POSIX shell argument, quoting it only when it
// holds characters outside the plain command-line set.
func Quote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && !strings.ContainsRune("-_./:=,", r)
	}) == -1 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

// RepinProject prefers double quotes that also work in Command Prompt and PowerShell.
// Fall back to POSIX single quotes when double quotes can't preserve the name across shells.
func RepinProject(s string) string {
	needsQuotes := s == "" || strings.HasPrefix(s, "=") // Zsh expands =command to its path.
	for _, r := range s {
		switch {
		case strings.ContainsRune("\"$`\\%!“”„", r):
			return Quote(s)
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', strings.ContainsRune("-_./:=", r):
			continue
		default:
			needsQuotes = true
		}
	}
	if needsQuotes {
		return `"` + s + `"`
	}
	return s
}
