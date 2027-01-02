//nolint:revive // api is the public package namespace used throughout the repo.
package api

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"

	"github.com/danielgtaylor/huma/v2"
)

// ErrorBody is the inner payload of an error envelope.
type ErrorBody struct {
	Code    string  `json:"code"`
	Message string  `json:"message"`
	Hint    string  `json:"hint,omitempty"`
	Data    JSONMap `json:"data,omitempty"`
}

// ErrorEnvelope is the stable wire shape for non-2xx responses.
type ErrorEnvelope struct {
	Status int       `json:"status"`
	Error  ErrorBody `json:"error"`
}

// ParsePrefixedErrorEnvelope decodes a hub error following an optional prefix.
func ParsePrefixedErrorEnvelope(raw string) (string, ErrorBody, bool) {
	start := strings.IndexByte(raw, '{')
	if start < 0 {
		return "", ErrorBody{}, false
	}
	var envelope ErrorEnvelope
	if err := json.Unmarshal([]byte(raw[start:]), &envelope); err != nil {
		return "", ErrorBody{}, false
	}
	return raw[:start], envelope.Error, true
}

const (
	// StatusClientClosedRequest is the non-standard 4xx status used when a
	// client closes or cancels an HTTP request before the server responds.
	StatusClientClosedRequest = 499

	CodeClientClosed = "client_closed"
	CodeShuttingDown = "shutting_down"
	CodeServerBusy   = "server_busy"
	CodeClaimPending = "claim_pending"

	// RequestTimeoutHeader carries a non-streaming client's remaining request
	// budget in milliseconds so daemon handlers that forward to upstream peers
	// can return a diagnostic answer before the client gives up.
	RequestTimeoutHeader = "X-Kata-Request-Timeout-Ms"

	// ClaimAttemptHeader carries an opaque spoke-generated attempt identifier on
	// forwarded --if-unowned --ttl claims so the hub can distinguish a retry of
	// an ambiguous earlier attempt from a competing session sharing an actor.
	ClaimAttemptHeader = "X-Kata-Claim-Attempt"
)

// BusyRefusal classifies a 429 body and returns its busy message and code.
func BusyRefusal(body []byte, host string) (string, string, bool) {
	var envelope ErrorEnvelope
	_ = json.Unmarshal(body, &envelope)
	switch strings.TrimSpace(envelope.Error.Code) {
	case CodeServerBusy:
		return envelope.Error.Message, envelope.Error.Code, true
	case "", "admission_limited":
		return host + " is busy; try again in a minute", envelope.Error.Code, true
	default:
		return "", envelope.Error.Code, false
	}
}

// InspectBusyResponse reads a bounded error prefix and restores it for the caller.
func InspectBusyResponse(resp *http.Response, host string) (string, string, bool) {
	if resp == nil || resp.StatusCode != http.StatusTooManyRequests || resp.Body == nil {
		return "", "", false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(body), resp.Body), resp.Body}
	if err != nil {
		return "", "", false
	}
	return BusyRefusal(body, host)
}

// APIError is the Go representation that handlers return; satisfies Huma's
// StatusError interface so the framework serializes the envelope verbatim.
// Plan 1 §4.6 fixes the public name as APIError; renaming would break the
// documented wire contract and CLI parser.
//
//nolint:revive // see comment above re: fixed Plan 1 §4.6 public name.
type APIError struct {
	Status       int
	Code         string
	Message      string
	Hint         string
	Data         map[string]any
	pureCanceled bool
}

// NewError constructs an APIError. Hint and data are optional.
func NewError(status int, code, message, hint string, data map[string]any) *APIError {
	return &APIError{Status: status, Code: code, Message: message, Hint: hint, Data: data}
}

// ErrShuttingDown is the cancel cause for requests ended by server shutdown.
// It wraps context.Canceled because net/http returns the cause from outbound
// calls, and callers must still recognize those errors as cancellation.
var ErrShuttingDown = fmt.Errorf("server is shutting down: %w", context.Canceled)

// NewRequestCanceledError constructs the response for a canceled request: 503
// shutting_down when the server ended it, otherwise 499 client_closed. The
// client of a request ended by shutdown is still connected and must not read
// the response as a rejection, because a write may already have committed.
func NewRequestCanceledError(ctx context.Context) *APIError {
	if context.Cause(ctx) == ErrShuttingDown {
		return NewError(http.StatusServiceUnavailable, CodeShuttingDown,
			"stopping; check any change was saved", "", nil)
	}
	return NewError(StatusClientClosedRequest, CodeClientClosed, "client closed request", "", nil)
}

// NewInternalError constructs a 500 internal APIError, remembering whether
// every branch of err is context.Canceled so Huma or middleware with request
// context can classify pure cancellation with NewRequestCanceledError.
func NewInternalError(err error) *APIError {
	return &APIError{
		Status:       http.StatusInternalServerError,
		Code:         "internal",
		Message:      err.Error(),
		pureCanceled: isPureCanceledError(err),
	}
}

// IsRequestCanceledContext reports whether ctx ended due to plain cancellation
// or server shutdown rather than a deadline or another cancel cause.
func IsRequestCanceledContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	cause := context.Cause(ctx)
	return cause == context.Canceled || cause == ErrShuttingDown
}

// IsRequestCanceled reports whether ctx ended due to plain cancellation or
// server shutdown and every branch of err is context.Canceled. Mixed joined
// errors, deadlines, and other cancel causes return false so real failures are
// never masked.
func IsRequestCanceled(ctx context.Context, err error) bool {
	return IsRequestCanceledContext(ctx) && isPureCanceledError(err)
}

func isPureCanceledError(err error) bool {
	switch e := err.(type) {
	case nil:
		return false
	case *APIError:
		return e.pureCanceled
	case interface{ Unwrap() []error }:
		hasCanceled := false
		for _, child := range e.Unwrap() {
			if child != nil {
				if !isPureCanceledError(child) {
					return false
				}
				hasCanceled = true
			}
		}
		return hasCanceled
	}
	if wrapped := errors.Unwrap(err); wrapped != nil {
		return isPureCanceledError(wrapped)
	}
	return err == context.Canceled
}

// Error implements the standard error interface.
func (e *APIError) Error() string {
	return fmt.Sprintf("%d %s: %s", e.Status, e.Code, e.Message)
}

// GetStatus implements huma.StatusError so the framework picks the right code.
func (e *APIError) GetStatus() int { return e.Status }

// Envelope returns the JSON body shape used in responses.
func (e *APIError) Envelope() ErrorEnvelope {
	return ErrorEnvelope{
		Status: e.Status,
		Error: ErrorBody{
			Code:    e.Code,
			Message: e.Message,
			Hint:    e.Hint,
			Data:    e.Data,
		},
	}
}

// MarshalJSON serializes the envelope so Huma's default response writer emits
// our wire shape rather than the framework default.
func (e *APIError) MarshalJSON() ([]byte, error) {
	return json.Marshal(e.Envelope())
}

// Schema implements huma.SchemaProvider so the generated OpenAPI document
// describes error responses with the true wire shape (ErrorEnvelope) rather
// than APIError's raw Go fields. Because APIError serializes via MarshalJSON,
// Huma's struct reflection would otherwise publish the flat, exported-name
// layout instead of the {status, error:{code,message,...}} envelope clients
// actually receive — a schema that lies about every error response.
func (e *APIError) Schema(r huma.Registry) *huma.Schema {
	return r.Schema(reflect.TypeFor[ErrorEnvelope](), true, "ErrorEnvelope")
}

// WrapErrorAdapter keeps Huma's validation status normalization local to one
// API. Huma writes a response status before running response transformers, so
// the adapter context must translate 422 to Kata's documented 400 at the first
// SetStatus call. This avoids mutating Huma's process-global error factories,
// which would otherwise affect unrelated APIs in an embedding host.
func WrapErrorAdapter(adapter huma.Adapter) huma.Adapter {
	return &errorAdapter{Adapter: adapter}
}

type errorAdapter struct {
	huma.Adapter
}

func (a *errorAdapter) Handle(operation *huma.Operation, handler func(huma.Context)) {
	a.Adapter.Handle(operation, func(ctx huma.Context) {
		handler(&errorContext{embeddedContext: ctx})
	})
}

type embeddedContext = huma.Context

type errorContext struct {
	embeddedContext
	statusWritten bool
}

// Unwrap preserves adapter access through Kata's status-normalizing context.
func (c *errorContext) Unwrap() huma.Context { return c.embeddedContext }

func (c *errorContext) SetStatus(status int) {
	if c.statusWritten {
		return
	}
	c.statusWritten = true
	c.embeddedContext.SetStatus(normalizeHumaStatus(status))
}

// TransformHumaError converts framework-generated errors to Kata's stable
// envelope. Explicit APIError values pass through unchanged unless they wrap a
// pure context.Canceled error on a canceled request. Setting the
// content type here also prevents Huma's default ErrorModel from leaving an
// application/problem+json header behind after transformation.
func TransformHumaError(ctx huma.Context, _ string, value any) (any, error) {
	if apiErr, ok := value.(*APIError); ok {
		if IsRequestCanceled(ctx.Context(), apiErr) {
			canceled := NewRequestCanceledError(ctx.Context())
			ctx.SetHeader("Content-Type", "application/json")
			ctx.SetStatus(canceled.Status)
			return canceled, nil
		}
		return value, nil
	}

	if model, ok := value.(*huma.ErrorModel); ok {
		ctx.SetHeader("Content-Type", "application/json")
		return apiErrorFromHuma(model), nil
	}

	if statusError, ok := value.(huma.StatusError); ok {
		status := normalizeHumaStatus(statusError.GetStatus())
		ctx.SetHeader("Content-Type", "application/json")
		return &APIError{
			Status:  status,
			Code:    codeForStatus(status),
			Message: statusError.Error(),
		}, nil
	}

	return value, nil
}

func apiErrorFromHuma(model *huma.ErrorModel) *APIError {
	status := normalizeHumaStatus(model.Status)
	details := make([]error, 0, len(model.Errors))
	for _, detail := range model.Errors {
		if detail != nil {
			details = append(details, detail)
		}
	}
	return &APIError{
		Status:  status,
		Code:    codeForStatus(status),
		Message: foldDetailsIntoMessage(model.Detail, details),
	}
}

func normalizeHumaStatus(status int) int {
	if status == http.StatusUnprocessableEntity {
		return http.StatusBadRequest
	}
	return status
}

// foldDetailsIntoMessage appends per-error detail to the generic huma
// validation message. Caps at 3 details so a request with many invalid
// fields doesn't produce a multi-paragraph error string; an "and N more"
// suffix replaces the truncated tail.
func foldDetailsIntoMessage(message string, errs []error) string {
	if len(errs) == 0 {
		return message
	}
	const maxDetails = 3
	parts := make([]string, 0, maxDetails)
	for i, e := range errs {
		if i == maxDetails {
			parts = append(parts, fmt.Sprintf("(and %d more)", len(errs)-maxDetails))
			break
		}
		parts = append(parts, formatErrorDetail(e))
	}
	return message + ": " + strings.Join(parts, "; ")
}

// formatErrorDetail extracts a "location: message" pair from an
// ErrorDetailer when possible; falls back to the error's own string.
// huma's validator sets Location for body/path/query field violations
// so the user can tell which field failed.
func formatErrorDetail(e error) string {
	if d, ok := e.(huma.ErrorDetailer); ok {
		det := d.ErrorDetail()
		if det != nil {
			loc := strings.TrimPrefix(det.Location, "body.")
			loc = strings.TrimPrefix(loc, "query.")
			loc = strings.TrimPrefix(loc, "path.")
			if loc != "" {
				return loc + ": " + det.Message
			}
			return det.Message
		}
	}
	return e.Error()
}

func codeForStatus(status int) string {
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return "validation"
	case http.StatusNotFound:
		return "not_found"
	case http.StatusConflict:
		return "conflict"
	case http.StatusPreconditionFailed:
		return "confirm_required"
	case http.StatusInternalServerError:
		return "internal"
	default:
		return "error"
	}
}

// WriteEnvelope writes an ErrorEnvelope JSON body with the given status code
// and Content-Type: application/json. Used by HTTP middleware that needs to
// emit the same wire shape as handler-returned APIErrors.
func WriteEnvelope(w http.ResponseWriter, status int, code, message string) {
	WriteAPIError(w, &APIError{Status: status, Code: code, Message: message})
}

// WriteAPIError writes an APIError as a JSON ErrorEnvelope preserving Hint and Data.
func WriteAPIError(w http.ResponseWriter, err *APIError) {
	body, _ := json.Marshal(ErrorEnvelope{
		Status: err.Status,
		Error:  ErrorBody{Code: err.Code, Message: err.Message, Hint: err.Hint, Data: err.Data},
	})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(err.Status)
	_, _ = w.Write(body)
}

// WriteRequestCanceled writes the NewRequestCanceledError envelope.
func WriteRequestCanceled(ctx context.Context, w http.ResponseWriter) {
	canceled := NewRequestCanceledError(ctx)
	WriteEnvelope(w, canceled.Status, canceled.Code, canceled.Message)
}

// NewRelayCrossProjectLinksError identifies the side whose links block relay setup or reset.
func NewRelayCrossProjectLinksError(side string) *APIError {
	message := "this daemon's copy of the project has cross-project issue links"
	location := "locally"
	if side == "hub" {
		message = "the project on the hub has cross-project issue links"
		location = "on the hub"
	}
	return NewError(http.StatusConflict, "relay_cross_project_links",
		message, "remove cross-project related, blocks, and parent links "+location+" before retrying; ask an operator on that side to remove links to projects you cannot access", nil)
}
