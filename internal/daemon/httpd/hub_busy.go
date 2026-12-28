package httpd

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
)

// HubBusyKey marks a context whose hub calls report a busy hub.
type HubBusyKey struct{}
type hubBusyTransport struct{ next http.RoundTripper }

// ObserveHubBusy makes c turn a hub's busy response into an API error.
func ObserveHubBusy(c *http.Client) {
	transport := c.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	c.Transport = hubBusyTransport{next: transport}
}

func (t hubBusyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err != nil || req.Context().Value(HubBusyKey{}) == nil {
		return resp, err
	}
	message, _, busy := api.InspectBusyResponse(resp, req.URL.Hostname())
	if !busy {
		return resp, nil
	}
	_ = resp.Body.Close()
	failure := api.NewError(http.StatusTooManyRequests, api.CodeServerBusy, message, "", nil)
	if hint := resp.Header.Get("Retry-After"); hint != "" {
		return nil, huma.ErrorWithHeaders(failure, http.Header{"Retry-After": []string{hint}})
	}
	return nil, failure
}

func withHubBusy(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), HubBusyKey{}, true)))
	})
}

// ForwardedHubBusy returns err when it says the hub is busy, and nil
// otherwise.
func ForwardedHubBusy(err error) error {
	var apiErr *api.APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusTooManyRequests && apiErr.Code == api.CodeServerBusy {
		return err
	}
	return nil
}

type syncHTTPStatusError interface {
	HTTPStatus() int
	HTTPBody() string
	HTTPRetryAfter() time.Duration
}

// SyncHubBusy returns a busy error for hubURL when err says a federation sync
// hit a busy hub, and nil otherwise.
func SyncHubBusy(err error, hubURL string) error {
	hub, parseErr := url.Parse(hubURL)
	if parseErr != nil {
		return nil
	}
	var message string
	var retryAfter time.Duration
	var found bool
	var walk func(error)
	walk = func(current error) {
		if current == nil {
			return
		}
		if status, ok := current.(syncHTTPStatusError); ok && status.HTTPStatus() == http.StatusTooManyRequests { //nolint:errorlint // The walk visits every wrapped and joined error itself.
			if busyMessage, _, busy := api.BusyRefusal([]byte(status.HTTPBody()), hub.Hostname()); busy {
				if !found {
					message = busyMessage
					found = true
				}
				retryAfter = max(retryAfter, status.HTTPRetryAfter())
			}
		}
		switch wrapped := current.(type) { //nolint:errorlint // The walk visits every wrapped and joined error itself.
		case interface{ Unwrap() []error }:
			for _, inner := range wrapped.Unwrap() {
				walk(inner)
			}
		case interface{ Unwrap() error }:
			walk(wrapped.Unwrap())
		}
	}
	walk(err)
	if !found {
		return nil
	}
	failure := api.NewError(http.StatusTooManyRequests, api.CodeServerBusy, message, "", nil)
	if retryAfter > 0 {
		seconds := (retryAfter + time.Second - 1) / time.Second
		return huma.ErrorWithHeaders(failure, http.Header{"Retry-After": []string{strconv.FormatInt(int64(seconds), 10)}})
	}
	return failure
}
