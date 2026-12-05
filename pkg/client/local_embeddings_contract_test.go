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
		_, _ = w.Write([]byte(`{"provider":"other","model":"example"}`))
	}))
	t.Cleanup(server.Close)
	transport, err := runtime.NewAPIClient(server.URL)
	require.NoError(t, err)
	client := generated.NewClient(transport)
	response, err := client.GetLocalEmbeddings(t.Context())
	require.NoError(t, err)
	require.NotNil(t, response.Model)
	require.Equal(t, "example", *response.Model)
	result, err := client.GetLocalEmbeddingsWithResponse(t.Context())
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, result.StatusCode)
}
