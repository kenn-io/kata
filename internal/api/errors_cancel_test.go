package api_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
)

func TestIsClientCanceled(t *testing.T) {
	dbErr := errors.New("database unreachable")
	hostShutdownErr := errors.New("host shutting down")

	canceledCtx, cancelPlain := context.WithCancel(t.Context())
	cancelPlain()

	deadlineCtx, cancelDeadline := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancelDeadline()

	customCauseCtx, cancelCustom := context.WithCancelCause(t.Context())
	cancelCustom(hostShutdownErr)

	wrappedCauseCtx, cancelWrapped := context.WithCancelCause(t.Context())
	cancelWrapped(fmt.Errorf("host shutdown: %w", context.Canceled))

	tests := []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{
			name: "plain cancel with raw context.Canceled",
			ctx:  canceledCtx,
			err:  context.Canceled,
			want: true,
		},
		{
			name: "plain cancel with wrapped context.Canceled",
			ctx:  canceledCtx,
			err:  fmt.Errorf("reading revision: %w", context.Canceled),
			want: true,
		},
		{
			name: "plain cancel with joined pure cancellations",
			ctx:  canceledCtx,
			err:  errors.Join(context.Canceled, fmt.Errorf("second: %w", context.Canceled)),
			want: true,
		},
		{
			name: "plain cancel with nil error",
			ctx:  canceledCtx,
			err:  nil,
			want: false,
		},
		{
			name: "plain cancel with mixed joined db error and context.Canceled",
			ctx:  canceledCtx,
			err:  errors.Join(dbErr, context.Canceled),
			want: false,
		},
		{
			name: "plain cancel with wrapped mixed joined error",
			ctx:  canceledCtx,
			err:  fmt.Errorf("outer: %w", errors.Join(context.Canceled, dbErr)),
			want: false,
		},
		{
			name: "plain cancel with real db error",
			ctx:  canceledCtx,
			err:  dbErr,
			want: false,
		},
		{
			name: "active context with internal context.Canceled",
			ctx:  t.Context(),
			err:  context.Canceled,
			want: false,
		},
		{
			name: "server deadline exceeded",
			ctx:  deadlineCtx,
			err:  context.DeadlineExceeded,
			want: false,
		},
		{
			name: "server deadline exceeded with context.Canceled error",
			ctx:  deadlineCtx,
			err:  context.Canceled,
			want: false,
		},
		{
			name: "custom cancel cause on context",
			ctx:  customCauseCtx,
			err:  context.Canceled,
			want: false,
		},
		{
			name: "custom cancel cause wrapping context.Canceled",
			ctx:  wrappedCauseCtx,
			err:  context.Canceled,
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, api.IsClientCanceled(tc.ctx, tc.err))
		})
	}
}

func TestResolveClientCanceledAndEnsureCancelled(t *testing.T) {
	dbErr := errors.New("storage failure")
	hostShutdownErr := errors.New("host shutting down")

	canceledCtx, cancelPlain := context.WithCancel(t.Context())
	cancelPlain()

	customCauseCtx, cancelCustom := context.WithCancelCause(t.Context())
	cancelCustom(hostShutdownErr)

	deadlineCtx, cancelDeadline := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancelDeadline()

	resolved := api.ResolveClientCanceled(canceledCtx, api.NewInternalError(fmt.Errorf("query: %w", context.Canceled)))
	var apiErr *api.APIError
	require.ErrorAs(t, resolved, &apiErr)
	assert.Equal(t, api.StatusClientClosedRequest, apiErr.Status)
	assert.Equal(t, api.CodeClientClosed, apiErr.Code)

	mixed := api.ResolveClientCanceled(canceledCtx, api.NewInternalError(errors.Join(dbErr, context.Canceled)))
	require.ErrorAs(t, mixed, &apiErr)
	assert.Equal(t, http.StatusInternalServerError, apiErr.Status)

	customResolved := api.ResolveClientCanceled(customCauseCtx, api.NewInternalError(context.Canceled))
	require.ErrorAs(t, customResolved, &apiErr)
	assert.Equal(t, http.StatusInternalServerError, apiErr.Status)

	ensurePlain := api.EnsureCancelled(canceledCtx)
	require.ErrorAs(t, ensurePlain, &apiErr)
	assert.Equal(t, api.StatusClientClosedRequest, apiErr.Status)

	ensureCustom := api.EnsureCancelled(customCauseCtx)
	require.ErrorIs(t, ensureCustom, context.Canceled)
	assert.False(t, api.IsClientClosedError(ensureCustom))

	ensureDeadline := api.EnsureCancelled(deadlineCtx)
	require.ErrorIs(t, ensureDeadline, context.DeadlineExceeded)
	assert.False(t, api.IsClientClosedError(ensureDeadline))

	assert.NoError(t, api.EnsureCancelled(t.Context()))
}
