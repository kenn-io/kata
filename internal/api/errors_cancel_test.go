package api_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
)

func cancelTestContexts(t *testing.T) (canceled, deadline, customCause, wrappedCause context.Context) {
	t.Helper()
	canceled, cancelPlain := context.WithCancel(t.Context())
	cancelPlain()
	deadline, cancelDeadline := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	t.Cleanup(cancelDeadline)
	customCause, cancelCustom := context.WithCancelCause(t.Context())
	cancelCustom(errors.New("host shutting down"))
	wrappedCause, cancelWrapped := context.WithCancelCause(t.Context())
	cancelWrapped(fmt.Errorf("host shutdown: %w", context.Canceled))
	return canceled, deadline, customCause, wrappedCause
}

type opaqueIsError struct{ cause error }

func (opaqueIsError) Error() string          { return "opaque sql error" }
func (e opaqueIsError) Is(target error) bool { return errors.Is(e.cause, target) }

func TestIsRequestCanceled(t *testing.T) {
	dbErr := errors.New("database unreachable")
	canceled, deadline, customCause, wrappedCause := cancelTestContexts(t)
	shutdown, cancelShutdown := context.WithCancelCause(t.Context())
	cancelShutdown(api.ErrShuttingDown)

	for _, tc := range []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{"plain cancel raw", canceled, context.Canceled, true},
		{"plain cancel wrapped", canceled, fmt.Errorf("reading revision: %w", context.Canceled), true},
		{"plain cancel joined pure", canceled, errors.Join(nil, context.Canceled, fmt.Errorf("second: %w", context.Canceled)), true},
		{"plain cancel internal api error", canceled, api.NewInternalError(context.Canceled), true},
		{"plain cancel internal api error wrapped", canceled, api.NewInternalError(fmt.Errorf("query: %w", context.Canceled)), true},
		{"plain cancel internal api error mixed", canceled, api.NewInternalError(errors.Join(dbErr, context.Canceled)), false},
		{"plain cancel opaque Is mixed", canceled, opaqueIsError{errors.Join(dbErr, context.Canceled)}, false},
		{"plain cancel nil error", canceled, nil, false},
		{"plain cancel mixed joined", canceled, errors.Join(dbErr, context.Canceled), false},
		{"plain cancel wrapped mixed joined", canceled, fmt.Errorf("outer: %w", errors.Join(context.Canceled, dbErr)), false},
		{"plain cancel real db error", canceled, dbErr, false},
		{"active context with canceled err", t.Context(), context.Canceled, false},
		{"server deadline exceeded", deadline, context.DeadlineExceeded, false},
		{"server deadline with canceled err", deadline, context.Canceled, false},
		{"shutdown raw", shutdown, context.Canceled, true},
		{"shutdown cause returned by outbound call", shutdown, fmt.Errorf("post: %w", api.ErrShuttingDown), true},
		{"shutdown mixed joined", shutdown, errors.Join(dbErr, context.Canceled), false},
		{"custom cancel cause", customCause, context.Canceled, false},
		{"custom cancel cause wrapping canceled", wrappedCause, context.Canceled, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, api.IsRequestCanceled(tc.ctx, tc.err))
		})
	}
}

func TestTransformHumaErrorRequestCancel(t *testing.T) {
	canceled, _, customCause, _ := cancelTestContexts(t)

	mux := http.NewServeMux()
	cfg := huma.DefaultConfig("test", "1")
	cfg.Transformers = append(cfg.Transformers, api.TransformHumaError)
	humaAPI := huma.NewAPI(cfg, api.WrapErrorAdapter(humago.NewAdapter(mux, "")))
	huma.Get(humaAPI, "/op", func(ctx context.Context, _ *struct{}) (*struct{}, error) {
		return nil, api.NewInternalError(ctx.Err())
	})

	for _, tc := range []struct {
		ctx        context.Context
		wantStatus int
		wantCode   string
	}{
		{canceled, api.StatusClientClosedRequest, api.CodeClientClosed},
		{customCause, http.StatusInternalServerError, "internal"},
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequestWithContext(tc.ctx, http.MethodGet, "/op", nil))
		var env api.ErrorEnvelope
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
		assert.Equal(t, tc.wantStatus, rec.Code)
		assert.Equal(t, tc.wantCode, env.Error.Code)
	}
}
