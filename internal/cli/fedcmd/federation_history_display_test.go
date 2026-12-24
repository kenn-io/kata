package fedcmd

import (
	"bytes"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
)

func TestFederationStatusHistoryDisplay(t *testing.T) {
	start := time.Date(2026, 11, 13, 21, 30, 0, 0, time.FixedZone("EST", -5*3600))
	for _, at := range []*time.Time{&start, nil} {
		body := api.FederationStatusBody{Statuses: []api.FederationProjectStatus{{ProjectName: "spoke-project", Role: "spoke", HistoryStartsAt: at}}}
		var human, agent bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&human)
		require.NoError(t, printFederationStatus(cmd, body))
		cmd.SetOut(&agent)
		require.NoError(t, printFederationStatusAgent(cmd, body))
		if at == nil {
			require.NotContains(t, human.String(), "history on this spoke")
			require.NotContains(t, agent.String(), "history_starts_at")
		} else {
			require.Contains(t, human.String(), "history on this spoke starts on 2026-11-14")
			require.Contains(t, agent.String(), "history_starts_at=2026-11-14T02:30:00Z")
		}
	}
}
