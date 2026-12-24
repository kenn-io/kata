package clitest

import (
	"net/http"
)

// RuntimeNotionRoundTripper adapts a function to http.RoundTripper.
type RuntimeNotionRoundTripper func(*http.Request) (*http.Response, error)

// RoundTrip calls the function.
func (f RuntimeNotionRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
