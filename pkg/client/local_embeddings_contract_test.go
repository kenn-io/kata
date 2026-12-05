package client_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/pkg/client/generated"
)

func TestLocalEmbeddingsGeneratedCalls(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"provider":"other"}`))
	}))
	t.Cleanup(server.Close)
	transport, err := runtime.NewAPIClient(server.URL)
	require.NoError(t, err)
	client := generated.NewClient(transport)
	_, err = client.GetLocalEmbeddings(t.Context())
	require.NoError(t, err)
	_, err = client.GetLocalEmbeddingsWithResponse(t.Context())
	require.NoError(t, err)
}
