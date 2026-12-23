package clitest

import (
	"fmt"
	"strings"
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
