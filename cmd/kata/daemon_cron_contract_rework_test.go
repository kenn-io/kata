package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestStandaloneDaemonReportsCronHealth(t *testing.T) {
	t.Setenv("KATA_AUTH_TOKEN", "test-token")
	_, runtime := readRuntimeRecordFromStartedDaemon(t, "127.0.0.1:0")
	client := &http.Client{Timeout: time.Second}
	var body []byte
	var lastErr error
	var status int
	ok := assert.Eventually(t, func() bool {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+runtime.Address+"/api/v1/health", nil)
		if err != nil {
			return false
		}
		request.Header.Set("Authorization", "Bearer test-token")
		response, err := client.Do(request)
		if err != nil {
			lastErr = err
			return false
		}
		status = response.StatusCode
		defer response.Body.Close()
		body, _ = io.ReadAll(response.Body)
		return response.StatusCode == http.StatusOK && bytesContainsCron(body)
	}, 3*time.Second, 50*time.Millisecond)
	if !ok {
		t.Fatalf("runtime=%+v status=%d err=%v health response: %s", runtime, status, lastErr, body)
	}
}

func bytesContainsCron(body []byte) bool { return strings.Contains(string(body), `"cron":`) }
