package commands

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/testenv"
)

func TestUnixConsumerHealthAndDiagnosisPreserveEndpoint(t *testing.T) {
	clitest.ResetFlags(t)
	env := testenv.New(t, testenv.WithAuthToken("endpoint-test-token"))
	path, _ := realdaemon.UnixConsumerEndpoint(t, env.URL)
	t.Setenv("KATA_SERVER", "unix://"+path)
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"health", []string{"health", "--json"}},
		{"diagnose", []string{"daemon", "diagnose", "--json"}},
		{"locate", []string{"daemon", "locate", "--json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, _, err := clitest.ExecuteRootCapture(t, t.Context(), tc.args...)
			require.NoError(t, err)
			var response struct {
				Selected struct {
					Endpoint string `json:"endpoint"`
				} `json:"selected"`
				Endpoint       string          `json:"endpoint"`
				Address        string          `json:"address"`
				RequestBaseURL json.RawMessage `json:"request_base_url"`
			}
			require.NoError(t, json.Unmarshal([]byte(out), &response))
			endpoint := response.Endpoint
			switch tc.name {
			case "health":
				endpoint = response.Selected.Endpoint
			case "locate":
				endpoint = response.Address
				assert.Nil(t, response.RequestBaseURL, "locate must omit the synthetic HTTP request base")
			}
			assert.Equal(t, "unix://"+path, endpoint)
			assert.NotContains(t, out, "kata.invalid")
			t.Logf("selected socket endpoint: %q", endpoint)
		})
	}
}
