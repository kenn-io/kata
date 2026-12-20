package testenv

import (
	"bufio"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// ReadSSEFrame skips heartbeat comments and returns the next nonempty frame.
func ReadSSEFrame(t testing.TB, reader *bufio.Reader) string {
	t.Helper()
	var out strings.Builder
	for {
		line, err := reader.ReadString('\n')
		require.NoError(t, err)
		if strings.HasPrefix(line, ":") {
			continue
		}
		if line == "\n" {
			if out.Len() != 0 {
				return out.String()
			}
			continue
		}
		out.WriteString(line)
	}
}
