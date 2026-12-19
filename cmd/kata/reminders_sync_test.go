package main

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

const cliRemindersList = "list-opaque-1"

func cliRemindersResponse() map[string]any {
	r := cliNotionResponse()
	binding := r["binding"].(map[string]any)
	binding["provider"] = "apple-reminders"
	binding["source_key"] = "apple-reminders:" + cliRemindersList
	binding["remote_id"] = cliRemindersList
	binding["display_name"] = "Work"
	binding["config"] = map[string]any{
		"list_id":      cliRemindersList,
		"list_name":    "Work",
		"since":        "2026-01-01T00:00:00Z",
		"title_prefix": false,
	}
	r["status"].(map[string]any)["provider"] = "apple-reminders"
	r["import"].(map[string]any)["source"] = "apple-reminders"
	return r
}

func TestRemindersSyncCommands(t *testing.T) {
	var paths []string
	env, dir := statusSyncCLIHTTP(t, true, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		if strings.HasSuffix(r.URL.Path, "/enable") {
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			require.Equal(t, "10m", body["interval"])
			require.Equal(t, "two-way", body["status_sync"])
			require.Equal(t, map[string]any{
				"list_id":      cliRemindersList,
				"since":        "2026-01-01T00:00:00Z",
				"title_prefix": false,
			}, body["config"])
		}
		require.NoError(t, json.NewEncoder(w).Encode(cliRemindersResponse()))
	})
	require.Contains(t, runCLI(t, env, dir, "sync", "apple-reminders", "enable", "--list-id", cliRemindersList, "--since", "2026-01-01", "--interval", "10m", "--title-prefix=false", "--status-sync=two-way"), "Apple Reminders sync enabled")
	require.Contains(t, runCLI(t, env, dir, "--agent", "sync", "apple-reminders", "once"), "OK apple-reminders-sync action=once")
	status := runCLI(t, env, dir, "sync", "apple-reminders", "status")
	for _, want := range []string{"Reminders", "Reminders list ID: " + cliRemindersList, "Reminders list name: Work", "Since: 2026-01-01T00:00:00Z", "Title prefix: false"} {
		require.Contains(t, status, want)
	}
	require.Contains(t, runCLI(t, env, dir, "sync", "apple-reminders", "disable"), "Apple Reminders sync disabled")
	require.Len(t, paths, 4)
	for i, action := range []string{"enable", "once", "status", "disable"} {
		method := "POST"
		if action == "status" {
			method = "GET"
		}
		require.Contains(t, paths[i], method+" /api/v1/projects/")
		require.True(t, strings.HasSuffix(paths[i], "/issue-sync/apple-reminders/"+action), paths[i])
	}
}

func TestRemindersEnableListNamePreservesExactValue(t *testing.T) {
	env, dir := notionCLIHTTP(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Config map[string]any `json:"config"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		require.Equal(t, "  Work  ", body.Config["list_name"])
		require.NotContains(t, body.Config, "list_id")
		require.NoError(t, json.NewEncoder(w).Encode(cliRemindersResponse()))
	})
	runCLI(t, env, dir, "sync", "apple-reminders", "enable", "--list-name", "  Work  ")
}

func TestRemindersEnableCutoffPresenceAndClear(t *testing.T) {
	for _, tc := range []struct {
		name, value, want string
		present           bool
	}{
		{name: "omitted", present: false},
		{name: "clear", value: "", want: "", present: true},
		{name: "offset", value: "2026-01-02T03:00:00+03:00", want: "2026-01-02T00:00:00Z", present: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, dir := notionCLIHTTP(t, func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Config map[string]any `json:"config"`
				}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				got, present := body.Config["since"]
				require.Equal(t, tc.present, present)
				if tc.present {
					require.Equal(t, tc.want, got)
				}
				require.NoError(t, json.NewEncoder(w).Encode(cliRemindersResponse()))
			})
			args := []string{"sync", "apple-reminders", "enable"}
			if tc.present {
				args = append(args, "--since", tc.value)
			}
			runCLI(t, env, dir, args...)
		})
	}
}

func TestRemindersEnableInvalidOptionsStayLocal(t *testing.T) {
	for _, args := range [][]string{
		{"--list-id", ""},
		{"--list-name", "  "},
		{"--list-id", cliRemindersList, "--list-name", "Work"},
		{"--since", "bad"},
		{"--since", "2026-01-01T00:00:00.123Z"},
		{"--interval", "0"},
		{"--interval", "1ms"},
		{"--status-sync", "everything"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			env, dir := notionCLIHTTP(t, func(http.ResponseWriter, *http.Request) { t.Fatal("invalid option reached daemon") })
			_, _, err := runCLIWithErr(t, env, dir, append([]string{"sync", "apple-reminders", "enable"}, args...)...)
			_ = requireCLIError(t, err, ExitValidation)
		})
	}
}

func TestRemindersEnableHelpExplainsMacAuthorization(t *testing.T) {
	cmd := newRemindersSyncEnableCmd()
	require.Contains(t, cmd.Example, `kata sync apple-reminders enable --list-name "Work"`)
	require.Contains(t, cmd.Long, "If macOS asks for Reminders access")
	require.Contains(t, cmd.Long, "System Settings > Privacy & Security > Reminders")
	require.NotContains(t, cmd.Long, "helper")
}

func TestRemindersPermissionGuidanceIsInteractiveOnly(t *testing.T) {
	resetFlags(t)
	stubIsTTY(t, true)
	previousTerminal := cronEditTerminal
	cronEditTerminal = func(*cobra.Command) bool { return true }
	t.Cleanup(func() { cronEditTerminal = previousTerminal })

	file, err := os.CreateTemp(t.TempDir(), "reminders-guidance-*.txt")
	require.NoError(t, err)
	require.NoError(t, file.Close())
	file, err = os.OpenFile(file.Name(), os.O_RDWR, 0o600)
	require.NoError(t, err)
	t.Cleanup(func() { _ = file.Close() })

	cmd := newRemindersSyncEnableCmd()
	cmd.SetIn(file)
	cmd.SetOut(file)
	cmd.SetErr(file)
	require.NoError(t, printRemindersPermissionGuidance(cmd))
	raw, err := os.ReadFile(file.Name())
	require.NoError(t, err)
	require.Contains(t, string(raw), remindersPermissionGuidance)

	require.NoError(t, file.Truncate(0))
	_, err = file.Seek(0, 0)
	require.NoError(t, err)
	flags.Quiet = true
	require.NoError(t, printRemindersPermissionGuidance(cmd))
	raw, err = os.ReadFile(file.Name())
	require.NoError(t, err)
	require.Empty(t, raw)

	for _, mode := range []outputMode{outputJSON, outputAgent} {
		flags.Quiet = false
		flags.Mode = mode
		require.NoError(t, file.Truncate(0))
		_, err = file.Seek(0, 0)
		require.NoError(t, err)
		require.NoError(t, printRemindersPermissionGuidance(cmd))
		raw, err = os.ReadFile(file.Name())
		require.NoError(t, err)
		require.Empty(t, raw)
	}
}
