package tui

import (
	"errors"
	"fmt"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/tui/tuiclient"
)

func TestCronProjectPauseBanner(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		t.Run(fmt.Sprintf("invalid=%t", invalid), func(t *testing.T) {
			m := cronFixture(t)
			metadata := db.JSONBlob(`{"cron.pause":{"paused_by":"operator","paused_at":"2026-01-02T03:04:05Z","reason":"Maintenance\nwindow"}}`)
			if invalid {
				metadata = `{"cron.pause":false}`
			}
			m.cron.data.project = tuiclient.CronProjectState{Pause: db.CronProjectPauseFromMetadata(metadata)}
			m = sendRune(m, '3') // the banner shows beyond the Jobs tab
			rendered := ansi.Strip(renderCron(m))
			require.Contains(t, rendered, "Project cron paused")
			if invalid {
				require.Contains(t, rendered, "invalid policy")
			} else {
				require.Contains(t, rendered, "operator")
				require.Contains(t, rendered, "Maintenance")
			}
		})
	}
}

// Failed refreshes retain visible policy and display their error; an absent
// pause from a successful refresh clears the banner.
func TestCronProjectPauseRefresh(t *testing.T) {
	m := cronFixture(t)
	m.cron.data.project.Pause = &db.CronProjectPause{PausedBy: "operator", Reason: "Maintenance"}
	incoming := *m.cron.data
	incoming.project = tuiclient.CronProjectState{}
	incoming.projectErr = errors.New("offline")
	m = m.cronLoaded(cronLoadedMsg(incoming))
	rendered := ansi.Strip(renderCron(m))
	require.Contains(t, rendered, "Project cron paused")
	require.Contains(t, rendered, "project policy: offline")
	incoming.projectErr = nil
	m = m.cronLoaded(cronLoadedMsg(incoming))
	require.NotContains(t, ansi.Strip(renderCron(m)), "Project cron paused")
}

func TestSnapshot_CronProjectPaused(t *testing.T) {
	defer snapshotInit(t)()
	m := cronFixture(t)
	m.width = 80
	m.cron.data.project.Pause = &db.CronProjectPause{PausedBy: "operator", Reason: "Maintenance"}
	assertGolden(t, "cron-jobs-project-paused-80", m.View().Content)
}

// Contract: ordinary project metadata events refresh the cached policy, while
// another project's events leave the current cron snapshot usable.
func TestCronProjectPauseMetadataEventRefresh(t *testing.T) {
	for _, projectID := range []int64{7, 8} {
		t.Run(fmt.Sprintf("project=%d", projectID), func(t *testing.T) {
			m := cronFixture(t)
			m.view = viewCron
			m.scope.projectID = 7
			m.cron.conn, m.cron.scope = m.connGen, m.scopeGen
			m.cron.data.events = m.cron.events
			m.cron.out = false
			reader := &cronReadTestAPI{data: *m.cron.data}
			reader.data.project = tuiclient.CronProjectState{Pause: &db.CronProjectPause{PausedBy: "operator", Reason: "Maintenance"}}
			m.api = reader
			next, _ := m.handleEventReceived(eventReceivedMsg{eventType: "project.metadata_updated", projectID: projectID})
			m = next.(Model)
			m, fetch := m.cronSync()
			if projectID != 7 {
				require.Nil(t, fetch)
				return
			}
			require.NotNil(t, fetch, "project policy event must invalidate cron snapshot")
			m = m.cronLoaded(fetch().(cronLoadedMsg))
			require.Contains(t, ansi.Strip(renderCron(m)), "Maintenance")
		})
	}
}
