package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStandaloneDaemonReportsCronHealth(t *testing.T) {
	t.Setenv("KATA_AUTH_TOKEN", "test-token")
	_, runtime := readRuntimeRecordFromStartedDaemon(t, "127.0.0.1:0")
	client := &http.Client{Timeout: time.Second}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+runtime.Address+"/api/v1/health", nil)
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer test-token")
	var body []byte
	var status int
	//nolint:kennlint // sleeptest: the first asynchronous sweep requires real database I/O; bounded polling observes its health.
	ok := assert.Eventually(t, func() bool {
		response, err := client.Do(request)
		if !assert.NoError(t, err) {
			return false
		}
		status = response.StatusCode
		var readErr error
		body, readErr = io.ReadAll(response.Body)
		closeErr := response.Body.Close()
		readOK := assert.NoError(t, readErr)
		closeOK := assert.NoError(t, closeErr)
		statusOK := assert.Equal(t, http.StatusOK, status, "health response: %s", body)
		return readOK && closeOK && statusOK && bytesContainsCron(body)
	}, 3*time.Second, 50*time.Millisecond)
	if !ok {
		t.Fatalf("runtime=%+v status=%d health response: %s", runtime, status, body)
	}
}

func bytesContainsCron(body []byte) bool { return strings.Contains(string(body), `"cron":`) }
