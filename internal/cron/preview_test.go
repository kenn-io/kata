package cron

import (
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

func TestPreviewJobStates(t *testing.T) {
	now := at(t, "2026-06-01T01:00:00Z")
	progress := RecurringProgress{Version: 1, Anchor: at(t, "2026-06-01T00:00:00Z"), Through: at(t, "2026-06-01T06:00:00Z")}
	for _, tc := range []struct {
		name, status            string
		parent                  *PreviewParent
		disabled, newer, legacy bool
	}{
		{"ready", "ready", &PreviewParent{Open: true, Progress: &progress}, false, false, false},
		{"missing parent", "unavailable", nil, false, false, false},
		{"missing progress", "unavailable", &PreviewParent{Open: true}, false, false, false},
		{"closed without progress", "unavailable", &PreviewParent{Open: false}, false, false, false},
		{"closed", "parent_closed", &PreviewParent{Open: false, Progress: &progress}, false, false, false},
		{"paused", "paused", nil, true, false, false},
		{"paused newer", "", nil, true, true, false},
		{"closed legacy", "parent_closed", &PreviewParent{Open: false, Progress: &progress}, false, false, true},
		{"paused legacy", "paused", nil, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := nativeJob(t)
			job.Enabled = !tc.disabled
			if tc.newer {
				job.Version = 2
			}
			if tc.legacy {
				job.Trigger = Trigger{Kind: "cron", Cron: "0 0 30 2 *"}
			}
			got, err := PreviewJob(job, tc.parent, now, 1)
			if tc.newer {
				require.ErrorIs(t, err, ErrInvalid)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.status, got.Status)
			if tc.status == "ready" {
				require.Equal(t, times(t, "2026-06-01T08:00:00Z"), got.Times)
			} else {
				require.Empty(t, got.Times)
			}
		})
	}
}

func TestPreviewJobAdapterStates(t *testing.T) {
	now := at(t, "2026-06-01T01:00:00Z")
	for _, tc := range []struct {
		name    string
		trigger Trigger
		status  string
	}{
		{"once exhausted", Trigger{Kind: "once", At: "2026-05-01T00:00:00Z"}, "exhausted"},
		{"adapter interval", Trigger{Kind: "interval", IntervalSeconds: 3600}, "unsupported"},
		{"adapter every", Trigger{Kind: "cron", Cron: "@every 1h"}, "unsupported"},
		{"local timezone", Trigger{Kind: "cron", Cron: "0 9 * * *", Timezone: "Local"}, "unavailable"},
		{"local directive", Trigger{Kind: "cron", Cron: "TZ=Local 0 9 * * *"}, "unavailable"},
		{"double quoted local", Trigger{Kind: "cron", Cron: `CRON_TZ="Local" 0 9 * * *`}, "unavailable"},
		{"single quoted local", Trigger{Kind: "cron", Cron: `TZ='Local' 0 9 * * *`}, "unavailable"},
		{"quoted named override", Trigger{Kind: "cron", Cron: `TZ="America/New_York" 0 9 * * *`, Timezone: "Local"}, "ready"},
		{"explicit zone", Trigger{Kind: "cron", Cron: "TZ=UTC 0 9 * * *", Timezone: "Local"}, "ready"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := PreviewJob(adapterJob(t, tc.trigger), nil, now, 3)
			require.NoError(t, err)
			require.Equal(t, tc.status, got.Status)
		})
	}
}

// A preview matches delivery: a paused project delivers nothing, an unreadable
// cutoff blocks the job, and a cutoff skips the instants it discarded.
func TestPreviewControlledJob(t *testing.T) {
	now := at(t, "2026-06-01T01:00:00Z")
	progress := RecurringProgress{Version: 1, Anchor: at(t, "2026-06-01T00:00:00Z"), Through: at(t, "2026-06-01T06:00:00Z")}
	parent := &PreviewParent{Open: true, Progress: &progress}
	cutoff := at(t, "2026-06-01T12:30:00Z")
	adapter := adapterJob(t, Trigger{Kind: "cron", Cron: "0 * * * *", Timezone: "UTC"})
	for _, tc := range []struct {
		name     string
		job      JobDefinition
		controls PreviewControls
		status   string
		first    string
	}{
		{"native without controls", nativeJob(t), PreviewControls{}, "ready", "2026-06-01T08:00:00Z"},
		{"native cutoff", nativeJob(t), PreviewControls{Passover: &cutoff}, "ready", "2026-06-01T14:00:00Z"},
		{"adapter cutoff", adapter, PreviewControls{Passover: &cutoff}, "ready", "2026-06-01T13:00:00Z"},
		{"project paused", nativeJob(t), PreviewControls{ProjectPaused: true, Passover: &cutoff}, "project_paused", ""},
		{"invalid cutoff", adapter, PreviewControls{PassoverInvalid: true}, "unavailable", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := PreviewControlledJob(tc.job, parent, tc.controls, now, 1)
			require.NoError(t, err)
			require.Equal(t, tc.status, got.Status)
			if tc.first == "" {
				require.Empty(t, got.Times)
				return
			}
			require.Equal(t, times(t, tc.first), got.Times)
		})
	}
	require.Equal(t, at(t, "2026-06-01T06:00:00Z"), parent.Progress.Through, "the caller's progress is unchanged")
	disabled := nativeJob(t)
	disabled.Enabled = false
	got, err := PreviewControlledJob(disabled, parent, PreviewControls{ProjectPaused: true}, now, 1)
	require.NoError(t, err)
	require.Equal(t, "paused", got.Status, "a paused job reads as paused under a paused project")
}

func previewJob(t testing.TB) JobDefinition {
	j := adapterJob(t, Trigger{Kind: "cron", Cron: "0 9 * * *", Timezone: "America/New_York"})
	j.Catchup = "latest"
	return j
}

func TestCronPreviewNativeIntervals(t *testing.T) {
	// A fresh hypothetical anchor may be the Go zero instant.
	job := previewJob(t)
	job.Action = Action{Kind: "notify", Recipient: "current-owner-or-author"}
	job.Issue.ParentUID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	job.Overlap = "allow"
	job.Trigger = Trigger{Kind: "interval", IntervalSeconds: 60}
	out, err := PreviewSchedule(job, nil, time.Time{}, 1)
	require.NoError(t, err)
	require.Len(t, out.Next, 1)
	require.Equal(t, time.Time{}.Add(time.Minute), out.Next[0].At)

	hegel.Test(t, func(ht *hegel.T) {
		seconds := int64(hegel.Draw(ht, hegel.Integers(60, 1000000)))
		count := hegel.Draw(ht, hegel.Integers(1, 100))
		from := time.Unix(int64(hegel.Draw(ht, hegel.Integers(0, 2000000000))), 0).UTC()
		job := previewJob(ht)
		job.Action = Action{Kind: "notify", Recipient: "current-owner-or-author"}
		job.Issue.ParentUID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
		job.Overlap = "allow"
		job.Trigger = Trigger{Kind: "interval", IntervalSeconds: seconds}
		job.Enabled = false
		out, err := PreviewSchedule(job, nil, from, count)
		require.NoError(ht, err)
		require.Equal(ht, "fresh_anchor", out.Basis)
		require.Equal(ht, "daemon", out.Delivery)
		require.Len(ht, out.Next, count)
		for i, fire := range out.Next {
			require.Equal(ht, from.Add(time.Duration(i+1)*time.Duration(seconds)*time.Second), fire.At)
		}

	}, hegel.WithTestCases(100), hegel.WithDatabase(t.TempDir()))
}

func TestCronPreviewBasesAndZones(t *testing.T) {
	from := time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC)
	job := previewJob(t)
	out, err := PreviewSchedule(job, nil, from, 3)
	require.NoError(t, err)
	require.Equal(t, "adapter_trigger", out.Basis)
	require.Equal(t, "2026-10-31T09:00:00-04:00", out.Next[0].Local)
	require.Equal(t, "2026-11-01T09:00:00-05:00", out.Next[1].Local)
	for _, trigger := range []Trigger{
		{Kind: "interval", IntervalSeconds: 60},
		{Kind: "cron", Cron: "@every 1h"},
		{Kind: "cron", Cron: "0 9 * * *"},
		{Kind: "cron", Cron: "0 9 * * *", Timezone: "Local"},
		{Kind: "cron", Cron: "TZ=Local 0 9 * * *"},
		{Kind: "manual"},
	} {
		job.Trigger = trigger
		out, err = PreviewSchedule(job, nil, from, 5)
		require.NoError(t, err)
		require.Empty(t, out.Next)
		if trigger.Kind == "manual" {
			require.Equal(t, "none", out.Basis)
		} else {
			require.Equal(t, "adapter_defined", out.Basis)
		}
	}
	job.Trigger = Trigger{Kind: "once", At: from.Add(time.Hour).Format(time.RFC3339)}
	out, err = PreviewSchedule(job, nil, from, 100)
	require.NoError(t, err)
	require.Len(t, out.Next, 1)
}
