package main

import (
	"bytes"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
)

func TestFederationStatusArtifactFailure(t *testing.T) {
	failure := "relay artifact exchange failed: hub relay returned 404: not found"
	body := api.FederationStatusBody{Statuses: []api.FederationProjectStatus{{ProjectName: "relay-project", Role: "spoke", LastError: &failure}}}
	var output bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&output)
	require.NoError(t, printFederationStatus(cmd, body))
	require.Contains(t, output.String(), "last error: "+failure)
}
