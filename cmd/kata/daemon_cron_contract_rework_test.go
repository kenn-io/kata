package main

import (
	"io"
	"net/http"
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
	//nolint:kennlint // sleeptest: the first asynchronous sweep requires real database I/O; bounded polling observes its health.
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		response, err := client.Do(request)
		if !assert.NoError(collect, err, "request health") {
			return
		}
		body, readErr := io.ReadAll(response.Body)
		closeErr := response.Body.Close()
		assert.NoError(collect, readErr, "read health response")
		assert.NoError(collect, closeErr, "close health response")
		assert.Equal(collect, http.StatusOK, response.StatusCode, "health response: %s", body)
		assert.Contains(collect, string(body), `"cron":`, "health response")
	}, 3*time.Second, 50*time.Millisecond)
}
