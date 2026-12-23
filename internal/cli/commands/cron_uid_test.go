package commands

import (
	"encoding/json/v2"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/uid"
)

// A CLI caller can retain a fresh request identity without a reachable daemon.
// Generation must not submit a request itself.
func TestCronNewUIDOffline(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	out, _, err := executeCronCLI(t, "http://127.0.0.1:1", nil, "new-uid")
	require.NoError(t, err)
	var result struct {
		UID string `json:"uid"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &result))
	require.True(t, uid.Valid(result.UID), out)
	require.Equal(t, strings.ToUpper(result.UID), result.UID)
}

// An unknown outcome names the request UID and TTL to retry with; a definite
// client error does not invite a retry.
func TestCronRequestRetryError(t *testing.T) {
	const id = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	transport := cronRequestRetryError(errors.New("connection reset"), id, 60)
	require.ErrorContains(t, transport, "--request-uid "+id+" --ttl 60")
	server := cronRequestRetryError(&cli.Error{HTTPStatus: 503, Message: "unavailable"}, id, 60)
	cliErr, ok := errors.AsType[*cli.Error](server)
	require.True(t, ok)
	require.Contains(t, cliErr.Hint, "--request-uid "+id)
	conflict := &cli.Error{HTTPStatus: 409, Message: "paused"}
	require.Same(t, conflict, cronRequestRetryError(conflict, id, 60))
}
