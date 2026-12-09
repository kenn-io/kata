package main

import (
	"bytes"
	"context"
	"io"
	"net/http"

	"go.kenn.io/kata/internal/cron"
)

// cronBundleResponseLimit bounds one daemon HTTP response so record metadata
// fits alongside a maximum-sized bundle without allowing unbounded reads.
var cronBundleResponseLimit = 2 * cron.BundleLimit

// cronBundleHTTP retains the selected daemon's transport, authentication and
// request budget, without applying generated current-write shapes to archives.
func cronBundleHTTP(ctx context.Context, a daemonAPI, method, path string, body []byte) (int, []byte, error) {
	request, err := http.NewRequestWithContext(ctx, method, a.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	request.Header.Set("Accept", "application/json")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	client := *a.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := client.Do(request) //nolint:gosec // Paths are built locally for the selected daemon; its existing transport pins bearer credentials to that origin.
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = response.Body.Close() }()
	limit := int64(cronBundleResponseLimit)
	raw, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err == nil && int64(len(raw)) > limit {
		return response.StatusCode, nil, cronCLIValidation("cron bundle response exceeds size limit")
	}
	if err == nil && response.StatusCode >= 300 && response.StatusCode < 400 {
		err = cronCLIValidation("cron bundle requests do not accept redirects")
	}
	return response.StatusCode, raw, err
}
