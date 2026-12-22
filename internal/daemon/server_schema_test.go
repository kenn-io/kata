package daemon

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServersDoNotShareAPISchemas(t *testing.T) {
	first := NewServer(ServerConfig{}).API().OpenAPI()
	want, err := first.YAML()
	require.NoError(t, err)
	wantJSON, err := first.MarshalJSON()
	require.NoError(t, err)

	for _, schema := range first.Components.Schemas.Map() {
		schema.Description = "changed"
		for _, property := range schema.Properties {
			property.Description = "changed"
		}
		clear(schema.Properties)
	}

	second := NewServer(ServerConfig{}).API().OpenAPI()
	got, err := second.YAML()
	require.NoError(t, err)
	assert.Equal(t, string(want), string(got))
	gotJSON, err := second.MarshalJSON()
	require.NoError(t, err)
	assert.Equal(t, string(wantJSON), string(gotJSON))
}

func BenchmarkNewServer(b *testing.B) {
	for b.Loop() {
		NewServer(ServerConfig{})
	}
}
