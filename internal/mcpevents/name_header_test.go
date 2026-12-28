package mcpevents_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/mcpevents"
)

type recordingBody struct {
	r     io.Reader
	reads int
}

func (b *recordingBody) Read(p []byte) (int, error) { b.reads++; return b.r.Read(p) }
func (b *recordingBody) Close() error               { return nil }

func TestNameHeaderHandlerSkipsBodyForOtherMethods(t *testing.T) {
	large := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"x","pad":"` + strings.Repeat("a", 3<<20) + `"}}`
	small := `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`
	for _, tc := range []struct{ method, body string }{
		{"tools/list", small},
		{"tools/call", large},
		{"events/list", small},
	} {
		t.Run(tc.method+"/"+strconv.Itoa(len(tc.body)), func(t *testing.T) {
			body := &recordingBody{r: strings.NewReader(tc.body)}
			var inner io.ReadCloser
			var readsBefore int
			next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				inner = r.Body
				readsBefore = body.reads
			})
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", nil)
			request.Body = body
			request.Header.Set("Mcp-Method", tc.method)
			mcpevents.NameHeaderHandler(next).ServeHTTP(httptest.NewRecorder(), request)
			require.NotNil(t, inner)
			assert.Same(t, body, inner)
			assert.Zero(t, readsBefore)
		})
	}
}
