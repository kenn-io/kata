package selection

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEditRequestIssueScopeAndCanonicalOrigin(t *testing.T) {
	for _, tc := range []struct {
		name, target, origin, handle, want string
		fail                               bool
	}{
		{"canonical origin", "http://EXAMPLE.com:80/api/v1/projects/1/issues/abc/actions/close", "http://example.com", "worker", "worker", false},
		{"different origin", "http://other.example/api/v1/issues/abc", "http://example.com", "worker", "", false},
		{"invalid origin", "http://example.com/api/v1/issues/abc", "://bad", "worker", "", false},
		{"prefixed resolve", "http://example.com/prefix/api/v1/projects/resolve", "http://example.com", "bad/handle", "", false},
		{"project rename", "http://example.com/api/v1/projects/1/actions/rename", "http://example.com", "bad/handle", "", false},
		{"token create", "http://example.com/api/v1/tokens", "http://example.com", "bad/handle", "", false},
		{"issue create", "http://example.com/api/v1/projects/1/issues", "http://example.com", "bad/handle", "", true},
		{"claim", "http://example.com/api/v1/projects/1/issues/abc/lease/actions/acquire", "http://example.com", "worker", "worker", false},
		{"ready claim", "http://example.com/api/v1/projects/1/ready/actions/claim", "http://example.com", "worker", "worker", false},
		{"ready claim invalid", "http://example.com/api/v1/projects/1/ready/actions/claim", "http://example.com", "bad/handle", "", true},
		{"ready claim cross-origin", "http://other.example/api/v1/projects/1/ready/actions/claim", "http://example.com", "worker", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, tc.target, nil)
			require.NoError(t, err)
			req.Header.Set(Header, "inherited")
			err = EditRequest(WithRequest(t.Context(), tc.handle), req, tc.origin)
			if tc.fail {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, req.Header.Get(Header))
		})
	}
}
