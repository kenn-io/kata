package main

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIssueSyncStatusShowsImportMode(t *testing.T) {
	for _, provider := range []string{"github", "todoist"} {
		for _, tc := range []struct {
			mode  outputMode
			field string
		}{{outputHuman, "Import mode: linked"}, {outputAgent, "import_mode=linked"}} {
			t.Run(provider+tc.field, func(t *testing.T) {
				resetFlags(t)
				flags.Mode = tc.mode
				var out bytes.Buffer
				raw := []byte(`{"status":{"state":"enabled","enabled":true},"binding":{"provider":"` + provider + `","config":{"link_only":true}}}`)
				require.NoError(t, issueSyncPrintBinding(&out, raw, provider, "status"))
				require.Contains(t, out.String(), tc.field)
			})
		}
	}
}
