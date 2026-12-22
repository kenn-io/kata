// Package shellquote renders arguments for suggested commands.
package shellquote

import "strings"

// Quote prefers double quotes that also work in Command Prompt and PowerShell.
// Fall back to POSIX single quotes when double quotes can't preserve the name across shells.
func Quote(s string) string {
	needsQuotes := s == "" || strings.HasPrefix(s, "=") // Zsh expands =command to its path.
	for _, r := range s {
		switch {
		case strings.ContainsRune("\"$`\\%!“”„", r):
			return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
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

// Operand quotes a positional argument, ending option parsing first if it looks like a flag.
func Operand(s string) string {
	if strings.HasPrefix(s, "-") {
		return "-- " + Quote(s)
	}
	return Quote(s)
}
