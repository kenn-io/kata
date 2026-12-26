package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/pkg/client/generated"
	"hegel.dev/go/hegel"
)

// Attribution joins the existing list fields; it never replaces them. Wide
// rows keep every field, and 80 columns keeps each tab's established fields.
func TestCronListsKeepExistingFields(t *testing.T) {
	for _, tc := range []struct {
		tab     rune
		width   int
		headers []string
		cells   []string
		absent  []string
	}{
		{'2', 70, []string{"State", "Trigger", "Last run"}, []string{"enabled", "Daily 07:00", "succeeded"}, []string{"Action"}},
		{'2', 80, []string{"State", "Trigger", "Action", "Last run"}, []string{"enabled", "Daily 07:00", "workflow Summary", "succeeded"}, nil},
		{'2', 160, []string{"State", "Trigger", "Action", "Last run", "Author"}, []string{"enabled", "Daily 07:00", "workflow Summary flow", "succeeded", "creator"}, nil},
		{'3', 80, []string{"Status", "Job", "Actor", "Executor", "Summary"}, []string{"succeeded", "Daily summary", "runner", "executor-a", "Report ready"}, nil},
		{'3', 160, []string{"Occurrence", "Started", "Ended", "Actor", "Executor", "Summary"}, []string{"2026-05-01", "05-01 10:00", "05-01 11:00", "runner", "executor-a", "Report ready"}, nil},
		{'4', 80, []string{"Steps", "Used by", "Last loaded run", "Updated", "Author"}, []string{"1 job", "succeeded", "05-01 12:00", "flow-creator"}, nil},
	} {
		m := sendRune(cronFixture(t), tc.tab)
		m.width = tc.width
		m.cron.data.jobs[0].Author = "creator"
		m.cron.data.workflows[0].Author = "flow-creator"
		m.cron.data.runs[0].Actor = "runner"
		m.cron.data.runs[0].OccurrenceKey = new("2026-05-01")
		if tc.tab == '2' {
			m.cron.data.lastRuns = map[string]generated.CronRun{historyJob: m.cron.data.runs[0]}
		}
		_, header, lines := cronScreen(m)
		require.Len(t, lines, 1)
		for _, h := range tc.headers {
			require.Contains(t, header, h, "tab %c width %d", tc.tab, tc.width)
		}
		for _, h := range tc.absent {
			require.NotContains(t, header, h, "tab %c width %d", tc.tab, tc.width)
		}
		for _, cell := range tc.cells {
			require.Contains(t, lines[0].text, cell, "tab %c width %d", tc.tab, tc.width)
		}
	}
}

func TestCronCompactJobsKeepState(t *testing.T) {
	for width := 40; width < 70; width++ {
		m := cronFixture(t)
		m.width = width
		m.cron.data.lastRuns = map[string]generated.CronRun{historyJob: m.cron.data.runs[0]}
		_, header, lines := cronScreen(m)
		require.Contains(t, header, "State", "width %d", width)
		require.Contains(t, lines[0].text, "enabled", "width %d", width)
		require.Contains(t, lines[0].text, "Daily", "width %d", width)
	}
}

// Definitions assign no execution actor, so the lists carry no constant
// column for it; the detail states the limit once.
func TestCronDefinitionUnknownAssignmentInDetail(t *testing.T) {
	for _, tab := range []rune{'2', '4'} {
		for width := 40; width <= 200; width += 8 {
			m := sendRune(cronFixture(t), tab)
			m.width = width
			_, header, lines := cronScreen(m)
			require.NotContains(t, header, "Actor", "tab %c width %d", tab, width)
			require.NotContains(t, lines[0].text, "unknown", "tab %c width %d", tab, width)
		}
		m := sendRune(cronFixture(t), tab)
		m.width, m.height = 100, 70
		m.cron.data.jobs[0].Definition.Options = map[string]any{"adapter": "adapter-a", "executor": "preferred-worker"}
		m.cron.data.runs[0].Actor = "runner"
		m = sendKey(m, tea.KeyEnter)
		if tab == '2' {
			m = withJobHistory(m, m.cron.data.runs)
		}
		view := ansi.Strip(m.viewBody())
		require.Contains(t, view, "worker (creator)")
		require.Regexp(t, `Actor: +unknown`, view)
		require.Regexp(t, `(?m)Runtime: +unknown *$`, view)
		if tab == '2' {
			require.Regexp(t, `Adapter preference: +adapter-a`, view)
			require.Regexp(t, `Executor preference: +preferred-worker`, view)
		}
		// Observed run evidence stays in run history, never in assignment.
		require.Contains(t, view, "actor runner · executor executor-a")
		require.NotRegexp(t, `(Actor|Runtime): +(runner|executor-a)`, view)
	}
}

func TestCronNativeJobRuntimeInDetail(t *testing.T) {
	m := cronFixture(t)
	m.width, m.height = 100, 70
	m.cron.data.jobs[0].Definition.Action.Kind = "notify"
	m.cron.data.jobs[0].Definition.Issue.ParentUID = new("01ARZ3NDEKTSV4RRFFQ69G5FB4")
	view := ansi.Strip(sendKey(m, tea.KeyEnter).viewBody())
	require.Regexp(t, `Runtime: +owning daemon \(health unknown\)`, view)
	require.NotRegexp(t, `Actor: +unknown`, view)
}

// A newer definition version may mean something this build does not know, so
// it gets no runtime, native classification or preferences.
func TestCronUnsupportedDefinitionVersionNotClassified(t *testing.T) {
	for _, tab := range []rune{'2', '4'} {
		m := sendRune(cronFixture(t), tab)
		m.width, m.height = 100, 70
		m.cron.data.jobs[0].Definition.Version = 2
		m.cron.data.jobs[0].Definition.Action.Kind = "notify"
		m.cron.data.jobs[0].Definition.Issue.ParentUID = new("01ARZ3NDEKTSV4RRFFQ69G5FB4")
		m.cron.data.jobs[0].Definition.Options = map[string]any{"adapter": "adapter-a"}
		m.cron.data.workflows[0].Definition.Version = 2
		m.cron.data.workflows[0].Definition.Options = map[string]any{"adapter": "adapter-a"}
		view := ansi.Strip(sendKey(m, tea.KeyEnter).viewBody())
		require.Regexp(t, `Runtime: +not classified \(definition version 2\)`, view)
		require.NotContains(t, view, "owning daemon")
		require.NotContains(t, view, "preference")
		require.NotRegexp(t, `Actor: +unknown`, view)
	}
}

func TestCronRunExecutorUnreported(t *testing.T) {
	for _, label := range []*string{nil, new(" \t")} {
		m := sendRune(cronFixture(t), '3')
		m.cron.data.runs[0].ExecutorLabel = label
		_, _, lines := cronScreen(m)
		require.Contains(t, lines[0].text, "unreported")
		view := ansi.Strip(sendKey(m, tea.KeyEnter).viewBody())
		require.Regexp(t, `Executor: +unreported`, view)
	}
}

func TestCronAttributionFiltersFullLabels(t *testing.T) {
	for _, tab := range []rune{'2', '3', '4'} {
		m := sendRune(cronFixture(t), tab)
		label := "distinctive-actor-with-long-name"
		m.cron.data.jobs[0].Author = label
		m.cron.data.workflows[0].Author = label
		m.cron.data.runs[0].Actor = label
		m = m.cronFilter(label)
		_, _, lines := cronScreen(m)
		require.Len(t, lines, 1, "tab %c", tab)
		m = m.cronFilter("missing-actor")
		_, _, lines = cronScreen(m)
		require.Empty(t, lines)
	}
	m := cronFixture(t)
	m.cron.data.jobs[0].Definition.Options = map[string]any{"adapter": "adapter-search-value"}
	m = m.cronFilter("adapter-search-value")
	_, _, lines := cronScreen(m)
	require.Len(t, lines, 1)
}

func TestCronAttributionRowsFitAndSanitize(t *testing.T) {
	for _, width := range []int{40, 60, 80, 120} {
		for _, tab := range []rune{'2', '3', '4'} {
			m := sendRune(cronFixture(t), tab)
			m.width = width
			m.cron.data.jobs[0].Author = "creator\n\x1b[31mspoof"
			m.cron.data.workflows[0].Author = "creator\n\x1b[31mspoof"
			m.cron.data.runs[0].Actor = "runner\n\x1b[31mspoof"
			m.cron.data.runs[0].ExecutorLabel = new("runtime\n\x1b[31mspoof")
			_, header, lines := cronScreen(m)
			require.LessOrEqual(t, ansi.StringWidth(header)+2, width)
			require.Len(t, lines, 1)
			require.NotContains(t, lines[0].text, "\n")
			require.NotContains(t, lines[0].text, "\x1b")
			require.LessOrEqual(t, ansi.StringWidth(lines[0].text)+2, width)
		}
	}
}

// Resizing changes visible columns, never which records match a query.
func TestCronFilterIndependentOfWidth(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		width := hegel.Draw(ht, hegel.Integers(40, 140))
		for _, tc := range []struct {
			tab   rune
			query string
		}{
			{'2', "enabled"}, {'2', "Daily 07:00"}, {'2', "workflow Summary flow"},
			{'3', "Daily summary"}, {'3', "Report ready"},
			{'3', "05-01 10:00"}, {'3', "05-01 11:00"},
			{'4', "1 job"}, {'4', "05-01 12:00"},
		} {
			m := sendRune(cronFixture(t), tc.tab)
			m.width = width
			m = m.cronFilter(tc.query)
			_, _, lines := cronScreen(m)
			require.Len(ht, lines, 1, "tab %c query %s width %d", tc.tab, tc.query, width)
		}
	}, hegel.WithTestCases(1000))
}

func TestCronCompactRunsRetainJobName(t *testing.T) {
	m := sendRune(cronFixture(t), '3')
	m.width = 69
	_, header, lines := cronScreen(m)
	require.Contains(t, header, "Job")
	require.Contains(t, lines[0].text, "Daily summary")
}

func TestCronHiddenStateSearchAt40(t *testing.T) {
	m := cronFixture(t)
	m.width = 40
	m = m.cronFilter("enabled")
	_, _, lines := cronScreen(m)
	require.Len(t, lines, 1)
}

// A definition's assignment fields never come from its run history, which
// appears only in the history section and the Last loaded run column.
func TestCronDefinitionResponsibilityIndependentOfHistory(t *testing.T) {
	assignment := func(m Model) []string {
		_, _, lines := cronScreen(sendKey(m, tea.KeyEnter))
		var fields []string
		for _, line := range lines {
			if strings.HasPrefix(line.text, "Actor:") || strings.HasPrefix(line.text, "Runtime:") {
				fields = append(fields, line.text)
			}
		}
		return fields
	}
	hegel.Test(t, func(ht *hegel.T) {
		actor := hegel.Draw(ht, hegel.Text())
		label := hegel.Draw(ht, hegel.Text())
		for _, tab := range []rune{'2', '4'} {
			m := sendRune(cronFixture(t), tab)
			m.width, m.height = 100, 70
			before := assignment(m)
			require.Len(ht, before, 2)
			m.cron.data.runs[0].Actor = actor
			m.cron.data.runs[0].ExecutorLabel = &label
			require.Equal(ht, before, assignment(m))
			m.cron.data.runs = nil
			require.Equal(ht, before, assignment(m))
		}
	}, hegel.WithTestCases(1000))
}

func TestCronAttributionHostileTextProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		// Exercise the supported table sizes, including both sides of compact mode.
		requireCronRowFits(ht, cronFixture(t), hegel.Draw(ht, hegel.Text()), hegel.Draw(ht, hegel.Integers(40, 240)))
	}, hegel.WithTestCases(1000))
}

// A terminal can draw these two cells wide, although they start with a
// character that is one cell wide on its own.
func TestCronAttributionFitsTextWithAmbiguousWidth(t *testing.T) {
	for name, text := range map[string]string{
		"half of a flag": "\U0001F1E6",
		"three halves":   "\U0001F1E6\U0001F1E7\U0001F1E8",
		"emoji style":    "\u2764\uFE0F",
		"keycap":         "1\uFE0F\u20E3",
	} {
		t.Run(name, func(t *testing.T) {
			for width := 40; width <= 240; width++ {
				requireCronRowFits(t, cronFixture(t), text, width)
			}
		})
	}
}

func requireCronRowFits(t require.TestingT, fixture Model, drawn string, width int) {
	text := "\x1b]0;title\a\n\t" + drawn
	for _, tab := range []rune{'2', '3', '4'} {
		m := sendRune(fixture, tab)
		m.width = width
		m.cron.data.jobs[0].Name, m.cron.data.jobs[0].Author = text, text
		m.cron.data.workflows[0].Name, m.cron.data.workflows[0].Author = text, text
		m.cron.data.runs[0].Actor, m.cron.data.runs[0].ExecutorLabel = text, &text
		_, _, lines := cronScreen(m)
		require.Len(t, lines, 1)
		require.NotContains(t, lines[0].text, "\n")
		require.NotContains(t, lines[0].text, "\x1b")
		require.LessOrEqual(t, ansi.StringWidth(lines[0].text)+2, width)
	}
}
