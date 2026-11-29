package cron

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBundleRejectsSourceRevisionAndUnsupportedDefinitions(t *testing.T) {
	b := testBundle()
	raw, err := json.Marshal(b)
	require.NoError(t, err)
	require.NotContains(t, string(raw), `"definition_event_uid"`)
	withRevision := strings.Replace(string(raw), `"name":"Inspect"`, `"definition_event_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAV","name":"Inspect"`, 1)
	_, err = ParseBundle([]byte(withRevision))
	require.Error(t, err)
}

func TestBundleRejectsUnsupportedDefinitionVersions(t *testing.T) {
	for _, kind := range []string{"workflow", "job"} {
		t.Run(kind, func(t *testing.T) {
			b := testBundle()
			if kind == "workflow" {
				b.Workflows[0].Definition = []byte(`{"version":2,"steps":[]}`)
			} else {
				b.Jobs = []BundleDefinition{{UID: bundleTestUID, Name: "job", Definition: []byte(`{"version":2}`)}}
			}
			require.Error(t, b.Validate())
		})
	}
}
