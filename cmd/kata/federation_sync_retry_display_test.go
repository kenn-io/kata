package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
)

func TestFederationStatusDirectSpokeCreationProof(t *testing.T) {
	for _, tc := range []struct {
		name, role   string
		direct, want bool
	}{
		{"direct", "spoke", true, true},
		{"relay", "spoke", false, false},
		{"hub", "hub", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&out)
			require.NoError(t, printFederationStatus(cmd, api.FederationStatusBody{Statuses: []api.FederationProjectStatus{{Role: tc.role, DirectSpoke: tc.direct}}}))
			if tc.want {
				require.Contains(t, out.String(), "creation proof: none (direct spoke; a bridge connection receives root receipts)")
			} else {
				require.NotContains(t, out.String(), "creation proof:")
			}
		})
	}
}

func TestFederationStatusAgentDirectSpoke(t *testing.T) {
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	require.NoError(t, printFederationStatusAgent(cmd, api.FederationStatusBody{Statuses: []api.FederationProjectStatus{
		{ProjectName: "direct", Role: "spoke", DirectSpoke: true},
		{ProjectName: "relay", Role: "spoke"},
		{ProjectName: "hub", Role: "hub"},
	}}))
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	require.Len(t, lines, 4)
	require.Contains(t, lines[1], "direct_spoke=true")
	require.Contains(t, lines[1], "creation_proof=none")
	require.NotContains(t, lines[2], "direct_spoke=")
	require.NotContains(t, lines[2], "creation_proof=")
	require.NotContains(t, lines[3], "direct_spoke=")
	require.NotContains(t, lines[3], "creation_proof=")
}

func TestFederationStatusSyncRetryPresentation(t *testing.T) {
	next := time.Date(2026, 1, 1, 0, 15, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		retry api.FederationSyncRetry
		human string
	}{
		{"refused", api.FederationSyncRetry{Reason: "refused", HTTPStatus: 403, Failures: 5, NextAttemptAt: next},
			"sync retry: hub refused the credential (403) on 5 attempts; next attempt 2026-01-01T00:15:00Z; to retry now, enroll again on the hub and run the join command it prints"},
		{"unavailable", api.FederationSyncRetry{Reason: "unavailable", HTTPStatus: 503, Failures: 1, NextAttemptAt: next},
			"sync retry: hub unavailable (503) on 1 attempt; next attempt 2026-01-01T00:15:00Z"},
		{"no answer", api.FederationSyncRetry{Reason: "unavailable", Failures: 1, NextAttemptAt: next},
			"sync retry: no answer from hub on 1 attempt; next attempt 2026-01-01T00:15:00Z"},
		{"held by hub pause", api.FederationSyncRetry{Reason: "unavailable", HTTPStatus: 429, NextAttemptAt: next},
			"sync retry: hub unavailable (429); next download attempt 2026-01-01T00:15:00Z"},
		{"relay links", api.FederationSyncRetry{Reason: "relay_cross_project_links", HTTPStatus: 409, Failures: 2, NextAttemptAt: next},
			"sync retry: relay hub refused cross-project links (409) on 2 attempts; next attempt 2026-01-01T00:15:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := api.FederationStatusBody{Statuses: []api.FederationProjectStatus{{ProjectName: "spoke-project", Role: "spoke", SyncRetry: &tc.retry}}}
			var human, agent bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&human)
			require.NoError(t, printFederationStatus(cmd, body))
			require.Contains(t, human.String(), tc.human)
			cmd.SetOut(&agent)
			require.NoError(t, printFederationStatusAgent(cmd, body))
			require.Contains(t, agent.String(), "sync_retry="+tc.retry.Reason)
			require.Contains(t, agent.String(), "sync_retry_next_attempt=2026-01-01T00:15:00Z")
		})
	}
}

// A provider-managed spoke gets its credential from the provider, so the
// refused line does not suggest a manual join.
func TestFederationStatusSyncRetryForProviderSpoke(t *testing.T) {
	retry := api.FederationSyncRetry{Reason: "refused", HTTPStatus: 401, Failures: 2, NextAttemptAt: time.Date(2026, 1, 1, 0, 15, 0, 0, time.UTC)}
	body := api.FederationStatusBody{Statuses: []api.FederationProjectStatus{{ProjectName: "spoke-project", Role: "spoke", ProviderStatus: "ready", SyncRetry: &retry}}}
	var human bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&human)
	require.NoError(t, printFederationStatus(cmd, body))
	require.Contains(t, human.String(), "sync retry: hub refused the credential (401) on 2 attempts; next attempt 2026-01-01T00:15:00Z\n")
}

func TestFederationStatusWithoutSyncRetry(t *testing.T) {
	body := api.FederationStatusBody{Statuses: []api.FederationProjectStatus{{ProjectName: "spoke-project", Role: "spoke"}}}
	var human, agent bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&human)
	require.NoError(t, printFederationStatus(cmd, body))
	require.NotContains(t, human.String(), "sync retry")
	cmd.SetOut(&agent)
	require.NoError(t, printFederationStatusAgent(cmd, body))
	require.NotContains(t, agent.String(), "sync_retry")
}

func TestFederationStatusReconciliationPresentation(t *testing.T) {
	next := time.Date(2026, 1, 1, 0, 15, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		rec      api.FederationConfigReconciliationStatus
		human    string
		want     []string
		notShown []string
	}{
		{
			name:  "provider failed with retry",
			rec:   api.FederationConfigReconciliationStatus{State: "pending", LastErrorCategory: "provider_failed", NextAttemptAt: &next},
			human: "reconciliation: pending; provider_failed; next attempt 2026-01-01T00:15:00Z",
			want: []string{
				"reconciliation=pending",
				"reconciliation_error=provider_failed",
				"reconciliation_next_attempt=2026-01-01T00:15:00Z",
			},
			notShown: []string{"reconciliation_status="},
		},
		{
			name:  "hub unavailable with http status",
			rec:   api.FederationConfigReconciliationStatus{State: "pending", LastErrorCategory: "hub_unavailable", LastErrorStatus: 503, NextAttemptAt: &next},
			human: "reconciliation: pending; hub_unavailable (503); next attempt 2026-01-01T00:15:00Z",
			want: []string{
				"reconciliation=pending",
				"reconciliation_error=hub_unavailable",
				"reconciliation_status=503",
				"reconciliation_next_attempt=2026-01-01T00:15:00Z",
			},
		},
		{
			name:  "conflict without retry",
			rec:   api.FederationConfigReconciliationStatus{State: "conflict", LastErrorCategory: "binding_conflict"},
			human: "reconciliation: conflict; binding_conflict",
			want: []string{
				"reconciliation=conflict",
				"reconciliation_error=binding_conflict",
			},
			notShown: []string{"reconciliation_status=", "reconciliation_next_attempt="},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := api.FederationStatusBody{Statuses: []api.FederationProjectStatus{{
				ProjectName:    "spoke-project",
				Role:           "spoke",
				ProviderStatus: "pending",
				Reconciliation: &tc.rec,
			}}}
			var human, agent bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&human)
			require.NoError(t, printFederationStatus(cmd, body))
			require.Contains(t, human.String(), tc.human)
			cmd.SetOut(&agent)
			require.NoError(t, printFederationStatusAgent(cmd, body))
			for _, field := range tc.want {
				require.Contains(t, agent.String(), field)
			}
			for _, field := range tc.notShown {
				require.NotContains(t, agent.String(), field)
			}
		})
	}
}

func TestFederationStatusWithoutReconciliation(t *testing.T) {
	body := api.FederationStatusBody{Statuses: []api.FederationProjectStatus{{ProjectName: "spoke-project", Role: "spoke"}}}
	var human, agent bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&human)
	require.NoError(t, printFederationStatus(cmd, body))
	require.NotContains(t, human.String(), "reconciliation:")
	cmd.SetOut(&agent)
	require.NoError(t, printFederationStatusAgent(cmd, body))
	require.NotContains(t, agent.String(), "reconciliation")
}

func TestFederationStatusProviderStatusPresentation(t *testing.T) {
	for _, tc := range []struct {
		status string
		human  string
	}{
		{"denied", "provider: denied by the credential provider; retrying automatically; grant access on the hub to resume"},
		{"pending", "provider: waiting for the credential provider to approve the request; sync resumes automatically"},
	} {
		t.Run(tc.status, func(t *testing.T) {
			body := api.FederationStatusBody{Statuses: []api.FederationProjectStatus{{ProjectName: "spoke-project", Role: "spoke", ProviderStatus: tc.status}}}
			var human, agent bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&human)
			require.NoError(t, printFederationStatus(cmd, body))
			require.Contains(t, human.String(), tc.human)
			cmd.SetOut(&agent)
			require.NoError(t, printFederationStatusAgent(cmd, body))
			require.Contains(t, agent.String(), "provider="+tc.status)
		})
	}
}
