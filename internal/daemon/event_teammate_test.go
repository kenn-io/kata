package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/teammate/selection"
	"go.kenn.io/kata/internal/transcript"
)

func TestScopedEventDisplayContribution(t *testing.T) {
	for _, kind := range []string{"issue.created", "issue.links_changed"} {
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
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.Header.Get("X-Kata-Teammate"))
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
	_, err = client.ClaimIssue(ctx, 42, "abc1", api.ClaimRequestBody{}, "attempt-1")
	require.NoError(t, err)
	_, err = client.ClaimStatus(ctx, 42, "abc1")
	require.NoError(t, err)
	require.Equal(t, []string{"POST worker-1", "POST worker-1", "GET "}, requests)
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

func TestEventTranscriptHeaderValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values []string
		want   string
	}{
		{"valid", []string{`{"agent":"worker","session_id":"one"}`}, "one"},
		{"invalid", []string{`{"agent":"!"}`}, ""},
		{"repeated", []string{`{"agent":"worker","session_id":"one"}`, `{"agent":"worker","session_id":"two"}`}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				called = true
				got, err := db.StampEventTranscript(r.Context(), "issue.updated", "example", `{}`)
				if err != nil {
					t.Fatal(err)
				}
				var payload map[string]any
				require.NoError(t, json.Unmarshal([]byte(got), &payload))
				if tc.want == "" {
					require.NotContains(t, payload, "transcript")
				} else {
					require.Equal(t, tc.want, payload["transcript"].(map[string]any)["session_id"])
				}
			})
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
			for _, v := range tc.values {
				req.Header.Add(transcript.Header, v)
			}
			withEventTeammate(next, selfAuthenticatedRouteMatcher{}).ServeHTTP(httptest.NewRecorder(), req)
			require.True(t, called)
		})
	}
}
