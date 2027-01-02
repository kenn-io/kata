// Package selection contains the small shared request-selection primitive.
package selection

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"go.kenn.io/kata/internal/httpurl"
	"go.kenn.io/kata/internal/lazyre"
	"go.kenn.io/kata/internal/transcript"
)

// Header carries display contribution independently of comment addressing.
const Header = "X-Kata-Teammate"

var handlePattern = lazyre.New(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Validate accepts an absent teammate or one portable teammate handle.
func Validate(value string) error {
	if value == "" || handlePattern.MatchString(value) {
		return nil
	}
	return errors.New("teammate must be 1-64 ASCII letters, digits, dots, underscores or hyphens, starting with a letter or digit")
}

type requestKey struct{}

// WithRequest freezes a request contribution. Empty explicitly clears a parent.
func WithRequest(ctx context.Context, handle string) context.Context {
	return context.WithValue(ctx, requestKey{}, handle)
}

// FromRequest distinguishes an explicit empty value from no selection.
func FromRequest(ctx context.Context) (string, bool) {
	value, ok := ctx.Value(requestKey{}).(string)
	return value, ok
}

// EditRequest applies the frozen selection only to issue mutations of the selected
// origin. It also strips inherited headers on reads and cross-origin redirects.
func EditRequest(ctx context.Context, req *http.Request, origin string) error {
	mutation := req.Method == http.MethodPost || req.Method == http.MethodPut || req.Method == http.MethodPatch || req.Method == http.MethodDelete
	selected, originErr := httpurl.CanonicalHTTPOrigin(origin)
	target, targetErr := httpurl.CanonicalHTTPOrigin(req.URL.String())
	issueMutation := strings.Contains(req.URL.Path, "/issues/") || strings.HasSuffix(req.URL.Path, "/issues") || strings.HasSuffix(req.URL.Path, "/ready/actions/claim")
	if !mutation || !issueMutation || originErr != nil || targetErr != nil || selected != target {
		req.Header.Del(Header)
		req.Header.Del(transcript.Header)
		return nil
	}
	if !strings.HasSuffix(req.URL.Path, "/actions/close") {
		if policy, ok := ctx.Value(transcriptPolicyKey{}).(func(string) string); ok && policy != nil {
			project, _ := ctx.Value(transcriptProjectKey{}).(string)
			if value := policy(project); value != "" {
				req.Header.Set(transcript.Header, value)
			}
		}
	}
	handle, present := FromRequest(ctx)
	if !present {
		return nil
	}
	if err := Validate(handle); err != nil {
		return err
	}
	req.Header.Del(Header)
	if handle != "" {
		req.Header.Set(Header, handle)
	}
	return nil
}

// WrapTransport prepares contribution once per transmitted HTTP hop. Reusing
// a decorated client replaces this owner rather than stacking preparation.
func WrapTransport(origin string, transport http.RoundTripper) http.RoundTripper {
	if existing, ok := transport.(requestTransport); ok {
		transport = existing.RoundTripper
	}
	if transport == nil {
		transport = http.DefaultTransport
	}
	return requestTransport{RoundTripper: transport, origin: origin}
}

type requestTransport struct {
	http.RoundTripper
	origin string
}

// CloseIdleConnections forwards client cleanup to the wrapped transport.
func (t requestTransport) CloseIdleConnections() {
	if closer, ok := t.RoundTripper.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func (t requestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	request := req.Clone(req.Context())
	if err := EditRequest(request.Context(), request, t.origin); err != nil {
		return nil, err
	}
	return t.RoundTripper.RoundTrip(request)
}

type transcriptPolicyKey struct{}
type transcriptProjectKey struct{}

// WithTranscriptPolicy installs a per-process selection evaluated per project.
func WithTranscriptPolicy(ctx context.Context, policy func(string) string) context.Context {
	return context.WithValue(ctx, transcriptPolicyKey{}, policy)
}

// WithTranscriptProject selects the project used by the transcript policy.
func WithTranscriptProject(ctx context.Context, project string) context.Context {
	return context.WithValue(ctx, transcriptProjectKey{}, project)
}
