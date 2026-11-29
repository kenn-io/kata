package main

import (
	"bytes"
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/testenv"
)

func TestCronBundleImportCopyUnboundRemoteDoesNotSendPath(t *testing.T) {
	for _, operation := range []string{"import", "copy"} {
		t.Run(operation, func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("fixture-token"))
			server, recorder := projectResolutionProxy(t, env, "")
			workspace := t.TempDir()
			t.Chdir(workspace)
			selection := selectProjectResolutionRemote(t, env, workspace, server.URL, "environment")
			id := cronCLIUID(t)
			b := cron.Bundle{Format: "kata.cron.bundle", Version: 1, Source: cron.BundleSource{ProjectUID: id, ProjectName: "spoke-project", ExportedAt: "2026-11-04T00:00:00Z"}, Jobs: []cron.BundleDefinition{}, Workflows: []cron.BundleDefinition{}}
			raw, err := json.Marshal(b)
			require.NoError(t, err)
			resetFlags(t)
			cmd := newRootCmd()
			var out, diagnostics bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&diagnostics)
			cmd.SetIn(bytes.NewReader(raw))
			cmd.SetContext(t.Context())
			args := []string{"cron", "import", "--file", "-", "--json"}
			if operation == "copy" {
				args = []string{"cron", "copy", "--job", id, "--to-project", "target-project", "--json"}
			}
			cmd.SetArgs(append(args, selection...))
			err = cmd.Execute()
			require.Empty(t, recorder.take(), "remote resolution must not receive client paths")
			assertCLIErrorMatches(t, err, unboundRemoteProjectError())
		})
	}
}
