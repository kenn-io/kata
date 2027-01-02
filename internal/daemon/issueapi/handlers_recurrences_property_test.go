//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package issueapi_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// Generate valid schedules and nonblank Unicode titles without NUL, which the
// API refuses. The date/interval subset keeps recurrence evaluation cheap.
func drawRecurrenceFields(ht *hegel.T) (rule, date, title string) {
	first := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	last := time.Date(2100, 12, 31, 0, 0, 0, 0, time.UTC)
	days := int(last.Sub(first) / (24 * time.Hour))
	date = first.AddDate(0, 0, hegel.Draw(ht, hegel.Integers(0, days))).Format("2006-01-02")
	frequency := hegel.Draw(ht, hegel.SampledFrom([]string{"DAILY", "WEEKLY", "MONTHLY", "YEARLY"}))
	interval := hegel.Draw(ht, hegel.Integers(1, 30))
	rule = fmt.Sprintf("FREQ=%s;INTERVAL=%d", frequency, interval)
	return rule, date, "Review " + hegel.Draw(ht, hegel.Text().MinCodepoint(1).MaxSize(128))
}

func TestPatchRecurrenceLocalCompatibilityProperty(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "example-project")
	hegel.Test(t, func(ht *hegel.T) {
		rule, date, title := drawRecurrenceFields(ht)
		for _, echo := range []bool{false, true} {
			rec := seedRecurrence(t, env, p.ID, "FREQ=WEEKLY", "1999-01-01", "Local", "Old title")
			body := map[string]any{"actor": "tester", "rrule": rule, "dtstart": date, "template": map[string]any{"title": title}}
			if echo {
				body["timezone"] = "Local"
			}
			raw, err := json.Marshal(body)
			require.NoError(ht, err)
			url := fmt.Sprintf("%s/api/v1/projects/%d/recurrences/%s", env.URL, p.ID, rec.UID)
			resp := daemontest.DoPatch(t, env, url, string(raw), `"rev-1"`)
			require.Equal(ht, http.StatusOK, resp.StatusCode, string(daemontest.ReadClose(t, resp)))
			require.Equal(ht, `"rev-2"`, resp.Header.Get("ETag"))
			// Read via HTTP too: historical values remain visible unchanged.
			resp = daemontest.DoGet(t, env, url)
			var out struct {
				Recurrence db.Recurrence `json:"recurrence"`
			}
			require.Equal(ht, http.StatusOK, resp.StatusCode)
			require.NoError(ht, json.Unmarshal(daemontest.ReadClose(t, resp), &out))
			require.Equal(ht, "Local", out.Recurrence.Timezone)
			require.Equal(ht, rule, out.Recurrence.RRule)
			require.Equal(ht, date, out.Recurrence.DTStart)
			require.Equal(ht, title, out.Recurrence.TemplateTitle)
			require.Equal(ht, int64(2), out.Recurrence.Revision)
			require.Equal(ht, &date, out.Recurrence.NextOccurrenceKey)
		}
	}, hegel.WithTestCases(24))
}

func TestPostRecurrenceAcceptedTimezoneProperty(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "example-project")
	hegel.Test(t, func(ht *hegel.T) {
		rule, date, title := drawRecurrenceFields(ht)
		// Enumerate the supported value classes; generate their schedules.
		for _, zone := range []string{"UTC", "America/New_York", "Europe/London", "Asia/Kathmandu", "US/Eastern", "Etc/GMT+5", ""} {
			body, err := json.Marshal(map[string]any{"actor": "tester", "rrule": rule, "dtstart": date, "timezone": zone, "template": map[string]any{"title": title}})
			require.NoError(ht, err)
			resp := daemontest.DoPost(t, env, fmt.Sprintf("%s/api/v1/projects/%d/recurrences", env.URL, p.ID), string(body))
			var out struct {
				Recurrence db.Recurrence `json:"recurrence"`
			}
			raw := daemontest.ReadClose(t, resp)
			require.Equal(ht, http.StatusCreated, resp.StatusCode, string(raw))
			require.NoError(ht, json.Unmarshal(raw, &out))
			require.Equal(ht, zone, out.Recurrence.Timezone)
			require.Equal(ht, rule, out.Recurrence.RRule)
			require.Equal(ht, date, out.Recurrence.DTStart)
			require.Equal(ht, title, out.Recurrence.TemplateTitle)
			require.Equal(ht, &date, out.Recurrence.NextOccurrenceKey)
		}
	}, hegel.WithTestCases(24))
}

func TestPatchRecurrenceLocalSwitchAwayAndBackProperty(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	p := daemontest.SeedProject(t, env, "example-project")
	hegel.Test(t, func(ht *hegel.T) {
		rule, date, title := drawRecurrenceFields(ht)
		for _, zone := range []string{"UTC", "America/New_York", "Europe/London", "Asia/Kathmandu", "US/Eastern", "Etc/GMT+5", ""} {
			rec := seedRecurrence(t, env, p.ID, "FREQ=WEEKLY", "1999-01-01", "Local", "Old title")
			body, err := json.Marshal(map[string]any{"actor": "tester", "rrule": rule, "dtstart": date, "timezone": zone, "template": map[string]any{"title": title}})
			require.NoError(ht, err)
			resp := daemontest.DoPatch(t, env, fmt.Sprintf("%s/api/v1/projects/%d/recurrences/%s", env.URL, p.ID, rec.UID), string(body), `"rev-1"`)
			var out struct {
				Recurrence db.Recurrence `json:"recurrence"`
			}
			raw := daemontest.ReadClose(t, resp)
			require.Equal(ht, http.StatusOK, resp.StatusCode, string(raw))
			require.NoError(ht, json.Unmarshal(raw, &out))
			require.Equal(ht, zone, out.Recurrence.Timezone)
			require.Equal(ht, rule, out.Recurrence.RRule)
			require.Equal(ht, date, out.Recurrence.DTStart)
			require.Equal(ht, title, out.Recurrence.TemplateTitle)
			require.Equal(ht, &date, out.Recurrence.NextOccurrenceKey)
			before := recurrenceWriteCursor(ht, env)
			resp = daemontest.DoPatch(t, env, fmt.Sprintf("%s/api/v1/projects/%d/recurrences/%s", env.URL, p.ID, rec.UID),
				`{"actor":"tester","timezone":"Local"}`, fmt.Sprintf(`"rev-%d"`, out.Recurrence.Revision))
			assertLocalTimezoneError(ht, resp.StatusCode, daemontest.ReadClose(t, resp))
			after, err := env.DB.GetRecurrenceByUID(t.Context(), rec.UID)
			require.NoError(ht, err)
			require.Equal(ht, out.Recurrence, after)
			require.Equal(ht, before, recurrenceWriteCursor(ht, env))
		}
	}, hegel.WithTestCases(24))
}
