package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
)

func TestFederationStatusReplayHorizonPresentation(t *testing.T) {
	body := api.FederationStatusBody{Statuses: []api.FederationProjectStatus{
		{ProjectName: "spoke-a", Role: "spoke", ReplayHorizonEventID: 9},
		{ProjectName: "hub-a", Role: "hub", ReplayHorizonEventID: 501},
		{ProjectName: "zero", Role: "spoke"},
	}}
	var human, agent bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&human)
	require.NoError(t, printFederationStatus(cmd, body))
	assert.Contains(t, human.String(), "  push cursor: 0\n  replay horizon: hub event 9; history before it may be missing on this spoke\n")
	assert.Contains(t, human.String(), "  push cursor: 0\n  replay horizon: local event 501\n")
	assert.Equal(t, 2, strings.Count(human.String(), "replay horizon"))
	cmd.SetOut(&agent)
	require.NoError(t, printFederationStatusAgent(cmd, body))
	assert.Contains(t, agent.String(), " push_cursor=0 replay_horizon=9 ")
	assert.Contains(t, agent.String(), " push_cursor=0 replay_horizon=501 ")
	assert.Equal(t, 2, strings.Count(agent.String(), "replay_horizon"))
}
