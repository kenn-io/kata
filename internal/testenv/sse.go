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
	frame, err := NextSSEFrame(reader)
	require.NoError(t, err)
	return frame
}

// NextSSEFrame lets background readers stop when the stream closes.
func NextSSEFrame(reader *bufio.Reader) (string, error) {
	var out strings.Builder
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return "", err
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if line == "\n" {
			if out.Len() != 0 {
				return out.String(), nil
			}
			continue
		}
		out.WriteString(line)
	}
}
