package main

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	kataclient "go.kenn.io/kata/pkg/client"
)

// An attributed beat keeps its bytes and replay reader through SDK transport.
func TestCronRuntimeCLIWireBody(t *testing.T) {
	for _, tc := range []struct {
		name, actor string
		atLimit     bool
	}{
		{"html", "<>&", false},
		{"unicode separator", "\u2028", false},
		{"request limit", strings.Repeat("<", cron.RuntimeBeatLimit-50), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := struct {
				Actor   string `json:"actor"`
				Adapter string `json:"adapter"`
				Label   string `json:"label"`
			}{tc.actor, "example", "worker"}
			raw, err := jsonv2.Marshal(body)
			require.NoError(t, err)
			if tc.atLimit {
				require.LessOrEqual(t, len(raw), cron.RuntimeBeatLimit)
				escaped, err := json.Marshal(body)
				require.NoError(t, err)
				require.Greater(t, len(escaped), cron.RuntimeBeatLimit)
			}
			calls := 0
			client, err := kataclient.NewWithHTTPClient("http://127.0.0.1", &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				calls++
				require.Equal(t, int64(len(raw)), request.ContentLength)
				got, err := io.ReadAll(request.Body)
				require.NoError(t, err)
				require.Equal(t, raw, got)
				require.NotNil(t, request.GetBody)
				for range 2 {
					replay, err := request.GetBody()
					require.NoError(t, err)
					got, err := io.ReadAll(replay)
					require.NoError(t, replay.Close())
					require.NoError(t, err)
					require.Equal(t, raw, got)
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
			})})
			require.NoError(t, err)
			_, err = (cronCLIOptions{resource: "runtime", action: "beat", identity: "01ARZ3NDEKTSV4RRFFQ69G5FAV"}).callWrite(daemonAPI{ctx: t.Context()}, client, 1, raw)
			require.NoError(t, err)
			require.Equal(t, 1, calls)
		})
	}
}
