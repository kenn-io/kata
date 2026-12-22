package metadataclient

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"github.com/stretchr/testify/require"
	kataclient "go.kenn.io/kata/pkg/client"
)

func TestFetchPreservesErrorWithoutResponse(t *testing.T) {
	// A decodable body in the error cannot replace a missing response.
	want := &runtime.ResponseDecodeError{
		StatusCode: http.StatusOK,
		Body:       []byte(`{"issue":{"short_id":"abc1","revision":7,"metadata":{"n":1e400}}}`),
		Err:        errors.New("number out of range"),
	}
	client, err := kataclient.New("http://127.0.0.1", kataclient.WithRequestEditor(func(context.Context, *http.Request) error {
		return want
	}))
	require.NoError(t, err)
	_, response, err := Fetch(t.Context(), client, 42, "abc1")
	require.Nil(t, response)
	require.ErrorIs(t, err, want)
}
