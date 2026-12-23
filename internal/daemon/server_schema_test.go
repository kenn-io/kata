package daemon

import (
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/testenv"
)

func TestServersDoNotShareAPISchemas(t *testing.T) {
	document := func(api *huma.OpenAPI) (string, string) {
		t.Helper()
		asYAML, err := api.YAML()
		require.NoError(t, err)
		asJSON, err := api.MarshalJSON()
		require.NoError(t, err)
		return string(asYAML), string(asJSON)
	}
	first := testenv.NewServer(httpd.Config{}).API().OpenAPI()
	existing := testenv.NewServer(httpd.Config{}).API().OpenAPI()
	wantYAML, wantJSON := document(first)

	minimum := first.Components.Schemas.Map()["RotateFederationEnrollmentRequestBody"].Properties["project_id"].Minimum
	require.NotNil(t, minimum)
	*minimum = -100
	for _, schema := range first.Components.Schemas.Map() {
		schema.Description = "changed"
		for _, property := range schema.Properties {
			property.Description = "changed"
			for i := range property.Enum {
				property.Enum[i] = "changed"
			}
		}
		for i := range schema.Required {
			schema.Required[i] = "changed"
		}
		clear(schema.Properties)
	}

	for name, api := range map[string]*huma.OpenAPI{
		"existing server": existing,
		"new server":      testenv.NewServer(httpd.Config{}).API().OpenAPI(),
	} {
		gotYAML, gotJSON := document(api)
		assert.Equal(t, wantYAML, gotYAML, name)
		assert.Equal(t, wantJSON, gotJSON, name)
	}
}

func BenchmarkNewServer(b *testing.B) {
	for b.Loop() {
		testenv.NewServer(httpd.Config{})
	}
}
