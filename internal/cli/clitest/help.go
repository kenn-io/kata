package clitest

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// HelpCommandLines returns the kata commands in help text, joining trailing
// backslash continuations. Long text only counts indented lines as commands.
func HelpCommandLines(text string, indented bool) ([]string, error) {
	var commands []string
	lines := strings.Split(text, "\n")
	for i := 0; i < len(lines); i++ {
		if indented && !strings.HasPrefix(lines[i], "  ") {
			continue
		}
		line := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(line, "kata ") {
			continue
		}
		for strings.HasSuffix(line, "\\") {
			if i+1 == len(lines) {
				return nil, fmt.Errorf("unfinished continuation: %s", line)
			}
			i++
			line = strings.TrimSuffix(line, "\\") + strings.TrimSpace(lines[i])
		}
		commands = append(commands, line)
	}
	return commands, nil
}

// SplitHelpWords splits the shell notation used in help: single and double
// quotes, with an unquoted "#", ">", "|", or "<<" after a space ending the command.
// Help text does not use backslash escapes inside a line.
func SplitHelpWords(line string) ([]string, error) {
	var words []string
	var word strings.Builder
	var quote rune
	started := false
	for i, ch := range line {
		switch {
		case quote != 0 && ch == quote:
			quote = 0
		case quote != 0:
			word.WriteRune(ch)
		case ch == '\'' || ch == '"':
			quote, started = ch, true
		case (strings.ContainsRune("#>|", ch) || strings.HasPrefix(line[i:], "<<")) && i > 0 && line[i-1] == ' ':
			return words, nil
		case ch == ' ' || ch == '\t':
			if started {
				words = append(words, word.String())
				word.Reset()
				started = false
			}
		default:
			word.WriteRune(ch)
			started = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unclosed quote")
	}
	if started {
		words = append(words, word.String())
	}
	return words, nil
}

// ValidateHelpCommand parses a command from help text with the real command
// tree, without running it.
func ValidateHelpCommand(line string) error {
	argv, err := SplitHelpWords(line)
	if err != nil {
		return err
	}
	if len(argv) == 0 || argv[0] != "kata" {
		return fmt.Errorf("expected kata command")
	}
	root := NewRootCmd()
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	cmd, rest, err := root.Find(argv[1:])
	if err != nil {
		return err
	}
	cmd.InitDefaultHelpFlag()
	if err := cmd.ParseFlags(rest); err != nil {
		return err
	}
	args := cmd.Flags().Args()
	// Find stops at the deepest known command, leaving a mistyped
	// subcommand in args. Help-only groups reject it in ValidateArgs below.
	if (!cmd.Runnable() || cmd == root) && len(args) > 0 {
		return fmt.Errorf("unresolved command path: %v", args)
	}
	if err := cmd.ValidateArgs(args); err != nil {
		return err
	}
	// An advertised command must also carry every flag it requires.
	return cmd.ValidateRequiredFlags()
}

// AssertClosedBodyStdinHeredoc checks that a guide passes comment text through a
// quoted heredoc that it also closes. The <<- operator strips tabs, but not
// spaces, from a heredoc terminator.
func AssertClosedBodyStdinHeredoc(t *testing.T, name, text string) {
	t.Helper()
	open, found := false, 0
	for line := range strings.SplitSeq(text, "\n") {
		if strings.Contains(line, "--body-stdin") && strings.HasSuffix(line, "<<-'EOF'") {
			if open {
				t.Errorf("%s: heredoc opened before the previous one closed", name)
			}
			open = true
			found++
		} else if open && strings.TrimLeft(line, "\t") == "EOF" {
			open = false
		}
	}
	if open {
		t.Errorf("%s: heredoc never closed by an EOF line with only tabs before it", name)
	}
	if found == 0 {
		t.Errorf("%s: no --body-stdin <<-'EOF' example", name)
	}
}

var claimCommand = regexp.MustCompile("kata claim [<\\w][^\\n`<#\"]*")

// AssertClaimsCarryTTL checks that each matched claim command names --ttl.
func AssertClaimsCarryTTL(t *testing.T, name, text string) {
	t.Helper()
	matches := claimCommand.FindAllString(text, -1)
	assert.NotEmpty(t, matches, name)
	for _, match := range matches {
		command := strings.TrimSpace(match)
		if strings.HasSuffix(command, "[flags]") {
			continue // the cobra usage line is a synopsis, not a command
		}
		assert.Contains(t, command, "--ttl", "%s: %q", name, command)
	}
}

// PrintedArgs splits a command that kata printed for a shell into the arguments
// after the program name. The fixtures need no escaped quotes.
func PrintedArgs(t *testing.T, command string) []string {
	t.Helper()
	require.NotContains(t, command, `\'`)
	var args []string
	var word strings.Builder
	quoted, started := false, false
	for _, r := range strings.TrimPrefix(command, "& ") + " " {
		switch {
		case r == '\'':
			quoted, started = !quoted, true
		case r == ' ' && !quoted:
			if started {
				args = append(args, word.String())
			}
			word.Reset()
			started = false
		default:
			word.WriteRune(r)
			started = true
		}
	}
	require.False(t, quoted, command)
	require.NotEmpty(t, args)
	require.Equal(t, "kata", args[0])
	return args[1:]
}
