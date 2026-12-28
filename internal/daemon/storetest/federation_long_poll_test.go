package storetest

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"time"

	"go.kenn.io/kata/internal/daemon/daemontest"
)

func sendLongPoll(ctx context.Context, client *http.Client, url string) daemontest.LongPollResult {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return daemontest.LongPollResult{Err: err}
	}
	request.Header.Set("Authorization", "Bearer long-poll-token")
	started := time.Now()
	response, err := client.Do(request) //nolint:gosec // test-owned loopback daemon
	if err != nil {
		return daemontest.LongPollResult{Err: err}
	}
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(response.Body)
	out := daemontest.LongPollResult{Err: err, Status: response.StatusCode, Header: response.Header, Raw: raw, Elapsed: time.Since(started)}
	if err == nil && response.StatusCode == http.StatusOK {
		out.Err = json.Unmarshal(raw, &out.Body)
	}
	return out
}
