package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/teammate/selection"
)

func TestScopedEventDisplayContribution(t *testing.T) {
	for _, kind := range []string{"issue.created", "issue.updated", "issue.commented", "issue.closed", "issue.links_changed", "issue.moved"} {
		t.Run(kind, func(t *testing.T) {
			payload, ok := scopedEventPayload(db.Event{Type: kind, Payload: `{"attributed_teammate":"worker-1","secret":"hidden-peer"}`})
			require.True(t, ok)
			var got map[string]any
			require.NoError(t, json.Unmarshal([]byte(payload), &got))
			require.Equal(t, "worker-1", got["attributed_teammate"])
			require.NotContains(t, got, "secret")
		})
	}
}

func TestScopedEventDisplayContributionPreservesSuppression(t *testing.T) {
	for _, tc := range []struct {
		name      string
		eventType string
		payload   string
	}{
		{
			name:      "created explicit empty",
			eventType: "issue.created",
			payload:   `{"metadata":{"teammate":"route-worker"},"attributed_teammate":""}`,
		},
		{
			name:      "commented explicit empty",
			eventType: "issue.commented",
			payload:   `{"teammate":"route-worker","attributed_teammate":""}`,
		},
		{
			name:      "created invalid handle",
			eventType: "issue.created",
			payload:   `{"metadata":{"teammate":"route-worker"},"attributed_teammate":"bad/handle"}`,
		},
		{
			name:      "commented invalid value",
			eventType: "issue.commented",
			payload:   `{"teammate":"route-worker","attributed_teammate":7}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload, ok := scopedEventPayload(db.Event{Type: tc.eventType, Payload: tc.payload})
			require.True(t, ok)
			var got map[string]any
			require.NoError(t, json.Unmarshal([]byte(payload), &got))
			require.Contains(t, got, "attributed_teammate")
			require.Equal(t, "", got["attributed_teammate"])
			if tc.eventType == "issue.created" {
				metadata, ok := got["metadata"].(map[string]any)
				require.True(t, ok)
				require.Equal(t, "route-worker", metadata["teammate"])
			} else {
				require.Equal(t, "route-worker", got["teammate"])
			}
		})
	}
}

func TestClaimForwardDisplayContribution(t *testing.T) {
	var requests []string
	var attempt, timeout string
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.Header.Get("X-Kata-Teammate"))
		if r.Header.Get(api.ClaimAttemptHeader) != "" {
			attempt = r.Header.Get(api.ClaimAttemptHeader)
			timeout = r.Header.Get(api.RequestTimeoutHeader)
		}
		require.Equal(t, "Bearer enrollment-token", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"granted":true}`))
	}))
	defer hub.Close()
	client, err := newClaimHubClient(t.Context(), hub.URL, "enrollment-token", false, nil)
	require.NoError(t, err)
	ctx := selection.WithRequest(t.Context(), "worker-1")
	_, err = client.AcquireClaim(ctx, 42, "abc1", api.ClaimActionBody{})
	require.NoError(t, err)
	timedCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	_, err = client.ClaimIssue(timedCtx, 42, "abc1", api.ClaimRequestBody{}, "attempt-1")
	require.NoError(t, err)
	_, err = client.ClaimStatus(ctx, 42, "abc1")
	require.NoError(t, err)
	require.Equal(t, []string{"POST worker-1", "POST worker-1", "GET "}, requests)
	require.Equal(t, "attempt-1", attempt)
	require.NotEmpty(t, timeout)
}

// Every request owns its contribution, including requests with no header.
func TestEventTeammateShadowsParent(t *testing.T) {
	for _, tc := range []struct{ name, method, header, want string }{
		{"absent", "POST", "", ""}, {"read", "GET", "worker-2", ""}, {"override", "POST", "worker-2", "worker-2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(selection.WithRequest(t.Context(), "parent-worker"))
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, tc.method, "/", nil)
			if tc.header != "" {
				req.Header.Set("X-Kata-Teammate", tc.header)
			}
			called := false
			withEventTeammate(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				called = true
				handle, _ := selection.FromRequest(r.Context())
				require.Equal(t, tc.want, handle)
				cancel()
				require.ErrorIs(t, r.Context().Err(), context.Canceled)
			}), selfAuthenticatedRouteMatcher{}).ServeHTTP(httptest.NewRecorder(), req)
			require.True(t, called)
		})
	}
}
