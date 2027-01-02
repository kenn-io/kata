package claimapi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/teammate/selection"
	"go.kenn.io/kata/pkg/client/generated"
)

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
	fwd, err := client.ForwardClient()
	require.NoError(t, err)
	_, err = fwd.ClaimNextReadyIssueWithResponse(ctx, &generated.ClaimNextReadyIssueRequestOptions{
		PathParams: &generated.ClaimNextReadyIssuePath{ProjectID: 42},
		Body:       &generated.ClaimNextReadyIssueBody{TTLSeconds: 300},
	})
	require.NoError(t, err)
	_, err = client.ClaimStatus(ctx, 42, "abc1")
	require.NoError(t, err)
	require.Equal(t, []string{"POST worker-1", "POST worker-1", "POST worker-1", "GET "}, requests)
}
