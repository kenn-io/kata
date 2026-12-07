package cron

import (
	"testing"

	"github.com/stretchr/testify/require"
)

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
