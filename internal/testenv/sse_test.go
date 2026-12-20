package testenv

import (
	"bufio"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReadSSEFrameSkipsHeartbeat(t *testing.T) {
	reader := bufio.NewReader(strings.NewReader(": keepalive\n\n: second\n\nevent: inbox.changed\ndata: {}\n\n"))
	require.Equal(t, "event: inbox.changed\ndata: {}\n", ReadSSEFrame(t, reader))
}
