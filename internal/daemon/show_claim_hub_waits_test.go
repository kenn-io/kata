package daemon

import (
	"net/http"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/assert"
	"go.kenn.io/kata/internal/api"
)

func TestClaimHubRetryAfterRespectsStatusAndLimit(t *testing.T) {
	now := time.Now()
	assert.Zero(t, claimHubRetryAfter(&claimHubStatusError{StatusCode: http.StatusNotFound, RetryAfter: time.Hour}, now))
	assert.Equal(t, time.Hour, claimHubRetryAfter(&claimHubStatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: 48 * time.Hour}, now))
	assert.Equal(t, time.Second, claimHubRetryAfter(&claimHubStatusError{StatusCode: http.StatusTooManyRequests, Body: `{"error":{"code":"signature_invalid"}}`, RetryAfter: time.Second}, now))
	assert.Zero(t, claimHubRetryAfter(&claimHubStatusError{StatusCode: http.StatusServiceUnavailable, Body: `{"error":{"code":"signature_invalid"}}`, RetryAfter: time.Second}, now))
	busy := api.NewError(http.StatusTooManyRequests, api.CodeServerBusy, "busy", "", nil)
	forwarded := huma.ErrorWithHeaders(busy, http.Header{"Retry-After": []string{"7200"}})
	assert.Equal(t, time.Hour, claimHubRetryAfter(forwarded, now))
}
