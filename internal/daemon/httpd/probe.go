package httpd

import (
	"context"
	"io"
	"net/http"
)

// BoundedProbeDoer retains probe body limits before generated response parsing.
type BoundedProbeDoer struct {
	Client *http.Client
	Limit  int64
}

// Do sends request and limits how much of the response body the caller can
// read.
func (d BoundedProbeDoer) Do(ctx context.Context, request *http.Request) (*http.Response, error) {
	response, err := d.Client.Do(request.WithContext(ctx)) //nolint:gosec // G704: generated probes use operator-configured daemon targets and their validated transports.
	if err != nil {
		return nil, err
	}
	limit := d.Limit
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		limit = 16 << 10
	}
	response.Body = boundedProbeBody{Reader: io.LimitReader(response.Body, limit), Closer: response.Body}
	return response, nil
}

type boundedProbeBody struct {
	io.Reader
	io.Closer
}
