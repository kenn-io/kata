package clitest

import (
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/google/shlex"
	"github.com/stretchr/testify/require"
)

// RetryShellArgs splits a suggested command as the shell of this system does and
// returns the arguments of kata.
func RetryShellArgs(t *testing.T, command string) []string {
	t.Helper()
	if runtime.GOOS != "windows" {
		words, err := shlex.Split(command)
		require.NoError(t, err)
		require.NotEmpty(t, words)
		return words[1:]
	}
	words := []string{}
	for _, quoted := range regexp.MustCompile(`'(?:[^']|'')*'`).FindAllString(command, -1) {
		words = append(words, strings.ReplaceAll(quoted[1:len(quoted)-1], "''", "'"))
	}
	require.NotEmpty(t, words)
	return words[1:]
}
