package cron

import (
	"encoding/json/v2"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

const executeJSON = `{"version":1,"kind":"job","trigger":{"kind":"manual"},"action":{"kind":"execute","prompt":"Review changes"},"issue":{"kind":"per-run","title":"Review"},"overlap":"forbid","catchup":"skip"}`

// Native definitions are versioned portable documents. Invalid envelopes cannot
// become saved jobs, including notify actions accidentally carrying execution.
func TestParseJob(t *testing.T) {
	t.Run("null options rejected on parse and raw request decode", func(t *testing.T) {
		raw := []byte(strings.Replace(executeJSON, `"version":1`, `"version":1,"options":null`, 1))
		_, err := ParseJob(raw)
		require.ErrorContains(t, err, "options must be an object")
		_, _, err = Normalize(raw, DecodeJobRequest)
		require.ErrorContains(t, err, "options must be an object")
	})
	t.Run("non-object options", func(t *testing.T) {
		for _, value := range []string{`[]`, `"text"`, `1`, `true`, `false`} {
			_, err := ParseJob([]byte(strings.Replace(executeJSON, `"version":1`, `"version":1,"options":`+value, 1)))
			require.ErrorContains(t, err, "options must be an object", value)
		}
	})
	for _, input := range []string{executeJSON,
		`{"version":1,"kind":"job","trigger":{"kind":"cron","cron":"0 9 * * 1-5"},"action":{"kind":"notify","recipient":"operator","message":"Review"},"issue":{"kind":"existing","uid":"01ARZ3NDEKTSV4RRFFQ69G5FAV"},"overlap":"forbid","catchup":"latest"}`,
		`{"version":1,"kind":"job","trigger":{"kind":"issue-deadline","issue_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAV","lead_seconds":1800},"action":{"kind":"notify","recipient":"operator/worker","message":"Due soon"},"overlap":"forbid","catchup":"latest"}`,
	} {
		job, err := ParseJob([]byte(input))
		require.NoError(t, err)
		require.False(t, job.Enabled)
	}
	for name, input := range map[string]string{
		"unknown version":    strings.Replace(executeJSON, `"version":1`, `"version":2`, 1),
		"unknown field":      strings.Replace(executeJSON, `"version":1`, `"version":1,"typo":true`, 1),
		"deadline execute":   strings.Replace(executeJSON, `"kind":"manual"`, `"kind":"issue-deadline","issue_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAV"`, 1),
		"notify with prompt": strings.Replace(executeJSON, `"kind":"execute"`, `"kind":"notify","recipient":"operator"`, 1),
		"bad workflow UID":   strings.Replace(executeJSON, `"prompt":"Review changes"`, `"workflow_uid":"workflow.yaml"`, 1),
		"local checkout":     strings.Replace(executeJSON, `"version":1`, `"version":1,"checkout_key":"/home/worker/repo"`, 1),
		"secret value":       strings.Replace(executeJSON, `"version":1`, `"version":1,"options":{"api_token":"secret"}`, 1),
		"oversized":          strings.Replace(executeJSON, `Review changes`, strings.Repeat("a", 256*1024), 1),
		"zero interval":      strings.Replace(executeJSON, `"kind":"manual"`, `"kind":"interval","interval_seconds":0`, 1),
		"bad timezone":       strings.Replace(executeJSON, `"kind":"manual"`, `"kind":"once","at":"2026-10-03T00:00:00Z","timezone":"Not/AZone"`, 1),
		"duplicate key":      strings.Replace(executeJSON, `"version":1`, `"version":1,"version":1`, 1),
	} {
		t.Run(name, func(t *testing.T) { _, err := ParseJob([]byte(input)); require.Error(t, err) })
	}
}

func TestNotifyJobMatchesInboxRecipientAndMessageLimits(t *testing.T) {
	newJob := func() JobDefinition {
		return JobDefinition{
			Version: 1,
			Kind:    "job",
			Trigger: Trigger{Kind: "manual"},
			Action:  Action{Kind: "notify", Recipient: "operator", Message: "Review"},
			Issue:   &IssuePolicy{Kind: "existing", UID: "01ARZ3NDEKTSV4RRFFQ69G5FAV"},
			Overlap: "forbid",
			Catchup: "skip",
		}
	}

	t.Run("recipient limit is in bytes", func(t *testing.T) {
		job := newJob()
		job.Action.Recipient = strings.Repeat("é", 64)
		require.NoError(t, job.Validate())
		job.Action.Recipient += "a"
		require.Error(t, job.Validate())
	})
	t.Run("message limit is in bytes", func(t *testing.T) {
		job := newJob()
		job.Action.Message = strings.Repeat("m", 1024)
		require.NoError(t, job.Validate())
		job.Action.Message = strings.Repeat("m", 1025)
		require.Error(t, job.Validate())
	})
	t.Run("current owner alias remains valid without a custom message", func(t *testing.T) {
		job := newJob()
		job.Action.Recipient = "current-owner-or-author"
		job.Action.Message = ""
		require.NoError(t, job.Validate())
	})
}

// Job references use the same workflow vocabulary as the CLI and run records.
func TestParseJobWorkflowReference(t *testing.T) {
	input := strings.Replace(executeJSON, `"prompt":"Review changes"`, `"workflow_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAV"`, 1)
	job, err := ParseJob([]byte(input))
	require.NoError(t, err)
	encoded, err := json.Marshal(job)
	require.NoError(t, err)
	var document struct {
		Action map[string]any `json:"action"`
	}
	require.NoError(t, json.Unmarshal(encoded, &document))
	require.Equal(t, "01ARZ3NDEKTSV4RRFFQ69G5FAV", document.Action["workflow_uid"])
}

// Enabling a job is shared configuration; activation is local to an adapter.
func TestEnabledIntervalJobParses(t *testing.T) {
	_, err := ParseJob([]byte(`{"version":1,"kind":"job","enabled":true,"trigger":{"kind":"interval","interval_seconds":60},"action":{"kind":"execute","prompt":"Review"},"issue":{"kind":"per-run","title":"Review"},"overlap":"allow","catchup":"skip"}`))
	require.NoError(t, err)
}

func TestParseWorkflow(t *testing.T) {
	workflow, err := ParseWorkflow([]byte(`{"version":1,"steps":[{"key":"inspect","kind":"command","command":"git status"},{"key":"review","kind":"prompt","prompt":"Review","after":["inspect"],"retries":100}]}`))
	require.NoError(t, err)
	require.Len(t, workflow.Steps, 2)
	require.Equal(t, 100, workflow.Steps[1].Retries)
	_, err = ParseWorkflow([]byte(`{"version":1,"steps":[]}`))
	require.Error(t, err)
	for _, tc := range []struct{ step, message string }{
		{`{"key":"bad key","kind":"command","command":"make"}`, `step 2 "bad key": step keys must be unique portable names`},
		{`{"key":"build","kind":"command","command":"make"}`, `step 2 "build": step keys must be unique portable names`},
		{`{"key":"ship","kind":"command","command":"make","retries":-1}`, `step 2 "ship": retry count must be between 0 and 100`},
		{`{"key":"ship","kind":"command","command":"make","retries":101}`, `step 2 "ship": retry count must be between 0 and 100`},
		{`{"key":"ship","kind":"command","command":"make","after":["ship"]}`, `step 2 "ship": dependencies must name earlier steps`},
		{`{"key":"ship","kind":"command","command":"make","after":["later"]}`, `step 2 "ship": dependencies must name earlier steps`},
		{`{"key":"ship","kind":"command"}`, `step 2 "ship": command step requires only command`},
		{`{"key":"ship","kind":"prompt"}`, `step 2 "ship": prompt step requires only prompt`},
		{`{"key":"ship","kind":"bogus"}`, `step 2 "ship": unknown step kind`},
		{`{"key":"ship","kind":"command","command":"make","options":{"token":"secret"}}`, `step 2 "ship":`},
	} {
		t.Run(tc.message, func(t *testing.T) {
			_, err := ParseWorkflow([]byte(`{"version":1,"steps":[{"key":"build","kind":"command","command":"make"},` + tc.step + `]}`))
			require.ErrorIs(t, err, ErrInvalid)
			require.Contains(t, err.Error(), tc.message)
		})
	}
}

// All representable prompt strings survive the native definition round trip;
// invalid UTF-8 is rejected by JSON before reaching the domain.
func TestJobPromptRoundTripProperty(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		prompt := rapid.String().Draw(t, "prompt")
		job, err := ParseJob([]byte(executeJSON))
		require.NoError(t, err)
		job.Action.Prompt = "Review: " + prompt
		encoded, err := json.Marshal(job)
		require.NoError(t, err)
		restored, err := ParseJob(encoded)
		require.NoError(t, err)
		require.Equal(t, job, restored)
	})
}

func TestUnsupportedVersionsRejectedProperty(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		version := rapid.Int().Draw(t, "version")
		if version == 1 {
			return
		}
		job, err := ParseJob([]byte(executeJSON))
		require.NoError(t, err)
		job.Version = version
		encoded, err := json.Marshal(job)
		require.NoError(t, err)
		_, err = ParseJob(encoded)
		require.Error(t, err)
	})
}

// Command and prompt variants obey the same exact document round-trip law,
// including non-default retries and dependency lists.
func TestWorkflowRoundTripProperty(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		texts := rapid.SliceOf(rapid.String()).Draw(t, "step text")
		if len(texts) == 0 {
			texts = []string{""}
		}
		workflow := WorkflowDefinition{Version: 1}
		for i, text := range texts {
			step := WorkflowStep{Key: fmt.Sprintf("step-%d", i), Retries: rapid.IntRange(0, 100).Draw(t, "retries")}
			if rapid.Bool().Draw(t, "command") {
				step.Kind = "command"
				step.Command = "echo " + text
			} else {
				step.Kind = "prompt"
				step.Prompt = "Review: " + text
			}
			if i > 0 && rapid.Bool().Draw(t, "dependency") {
				step.After = []string{workflow.Steps[i-1].Key}
			}
			workflow.Steps = append(workflow.Steps, step)
		}
		raw, err := json.Marshal(workflow)
		require.NoError(t, err)
		restored, err := ParseWorkflow(raw)
		require.NoError(t, err)
		require.Equal(t, workflow, restored)
	})
}

func TestCronCompatibility(t *testing.T) {
	for _, expression := range []string{"0 9 * JAN MON-FRI", "@hourly", "@daily", "@weekly", "@monthly", "@yearly", "@every 90m", "@every 1s"} {
		t.Run(expression, func(t *testing.T) {
			job, err := ParseJob([]byte(executeJSON))
			require.NoError(t, err)
			job.Trigger = Trigger{Kind: "cron", Cron: expression, Timezone: "UTC"}
			require.NoError(t, job.Validate())
		})
	}
	for _, expression := range []string{"@invented", "@every nonsense", "61 * * * *", "* * * * * *"} {
		require.Error(t, (Trigger{Kind: "cron", Cron: expression}).Validate())
	}
}

func TestWorkflowPortableTopLevelConfiguration(t *testing.T) {
	input := `{"version":1,"about":"Review a change","input":"Change reference","options":{"skip_permissions":false,"overwatch":{"agent":"reviewer","model":"example-model"}},"steps":[{"key":"review","kind":"prompt","prompt":"Review"}]}`
	workflow, err := ParseWorkflow([]byte(input))
	require.NoError(t, err)
	encoded, err := json.Marshal(workflow)
	require.NoError(t, err)
	require.JSONEq(t, input, string(encoded))
	for _, bad := range []string{
		strings.Replace(input, `"agent":"reviewer"`, `"api_token":"credential"`, 1),
		strings.Replace(input, `"agent":"reviewer"`, `"path":"/local/checkout"`, 1),
		strings.Replace(input, `"example-model"`, `"`+strings.Repeat("x", DefinitionLimit)+`"`, 1),
	} {
		_, err := ParseWorkflow([]byte(bad))
		require.Error(t, err)
	}
}

func TestRelativeDateOffsetRejectsDurationOverflow(t *testing.T) {
	job, err := ParseJob([]byte(executeJSON))
	require.NoError(t, err)
	for _, offset := range []int64{9223372037, -9223372037} {
		job.Issue = &IssuePolicy{Kind: "per-run", Title: "Result", ScheduledOffsetSeconds: &offset}
		require.Error(t, job.Validate())
		job.Issue = &IssuePolicy{Kind: "per-run", Title: "Result", DeadlineOffsetSeconds: &offset}
		require.Error(t, job.Validate())
	}
}

func TestDeadlineLeadDurationAdmission(t *testing.T) {
	for _, tc := range []struct {
		lead  int64
		valid bool
	}{
		{-1, false}, {0, true}, {9223372035, true}, {9223372036, true}, {9223372037, false}, {9223372036854775807, false},
	} {
		t.Run(fmt.Sprint(tc.lead), func(t *testing.T) {
			trigger := Trigger{Kind: "issue-deadline", IssueUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", LeadSeconds: tc.lead}
			require.Equal(t, tc.valid, trigger.Validate() == nil)
			raw := fmt.Sprintf(`{"version":1,"kind":"job","enabled":true,"trigger":{"kind":"issue-deadline","issue_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAV","lead_seconds":%d},"action":{"kind":"notify","recipient":"operator","message":"Attention"},"overlap":"forbid","catchup":"all"}`, tc.lead)
			_, err := ParseJob([]byte(raw))
			require.Equal(t, tc.valid, err == nil)
		})
	}
}

// An execute action names exactly one source of work. Whitespace counts as a
// prompt when a workflow is also named, so both fields are never stored.
func TestExecuteActionRequiresExactlyOnePromptOrWorkflow(t *testing.T) {
	const workflowUID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	for _, tc := range []struct {
		name     string
		prompt   string
		workflow string
		valid    bool
	}{
		{name: "prompt only", prompt: "Review changes", valid: true},
		{name: "workflow only", workflow: workflowUID, valid: true},
		{name: "neither", valid: false},
		{name: "whitespace prompt without workflow", prompt: " \t\n", valid: false},
		{name: "prompt and workflow", prompt: "Review changes", workflow: workflowUID, valid: false},
		{name: "whitespace prompt and workflow", prompt: " ", workflow: workflowUID, valid: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job, err := ParseJob([]byte(executeJSON))
			require.NoError(t, err)
			job.Action.Prompt = tc.prompt
			job.Action.WorkflowUID = tc.workflow
			err = job.Validate()
			if tc.valid {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrInvalid)
		})
	}
}

// Every seconds field must convert to time.Duration without overflow, matching
// the bound already applied to deadline leads and relative date offsets.
func TestDurationSecondsAdmission(t *testing.T) {
	const maxSeconds = int64(9223372036)
	set := map[string]func(*JobDefinition, int64){
		"interval": func(job *JobDefinition, seconds int64) {
			job.Trigger = Trigger{Kind: "interval", IntervalSeconds: seconds}
		},
		"grace":   func(job *JobDefinition, seconds int64) { job.GraceSeconds = seconds },
		"timeout": func(job *JobDefinition, seconds int64) { job.TimeoutSeconds = seconds },
	}
	for field, apply := range set {
		for _, tc := range []struct {
			seconds int64
			valid   bool
		}{
			{1, true}, {maxSeconds, true}, {maxSeconds + 1, false}, {math.MaxInt64, false},
		} {
			t.Run(fmt.Sprintf("%s/%d", field, tc.seconds), func(t *testing.T) {
				job, err := ParseJob([]byte(executeJSON))
				require.NoError(t, err)
				apply(&job, tc.seconds)
				err = job.Validate()
				if tc.valid {
					require.NoError(t, err)
					return
				}
				require.ErrorIs(t, err, ErrInvalid)
			})
		}
	}
}

// Dormant descriptors use the generic error; calendar failures explain the date.
func TestCronRejectsSchedulesThatNeverFire(t *testing.T) {
	for _, expression := range []string{"@manual", "@triggered", "@none", "CRON_TZ=UTC @manual", "CRON_TZ=UTC @triggered", "CRON_TZ=UTC @none", "0 0 30 2 *"} {
		for _, native := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/native=%t", expression, native), func(t *testing.T) {
				job, err := ParseJob([]byte(executeJSON))
				require.NoError(t, err)
				if native {
					job = nativeJob(t)
				}
				job.Trigger = Trigger{Kind: "cron", Cron: expression}
				err = job.Validate()
				require.ErrorIs(t, err, ErrInvalid)
				require.ErrorIs(t, err, ErrNeverFires)
				expected := ErrNeverFires.Error()
				if expression == "0 0 30 2 *" {
					expected += ": its day of month does not occur in its months"
				}
				require.EqualError(t, err, expected)
			})
		}
	}
}

// Sparse calendar dates, Vixie OR semantics, and historical zone gaps remain valid.
func TestCronAcceptsRareButRealSchedules(t *testing.T) {
	for _, trigger := range []Trigger{
		{Kind: "cron", Cron: "0 0 31 */2 *"},
		{Kind: "cron", Cron: "0 0 30 2 1"},
		{Kind: "cron", Cron: "0 0 30 2,4 *"},
		{Kind: "cron", Cron: "0 0 31 1-12/3 *"},
		{Kind: "cron", Cron: "@yearly"},
		{Kind: "cron", Cron: "CRON_TZ=Asia/Damascus 0 0 1 4 *", Timezone: "Asia/Damascus"},
		{Kind: "cron", Cron: "0 0 1 4 *", Timezone: "Asia/Damascus"},
		{Kind: "cron", Cron: "CRON_TZ=Asia/Damascus @yearly", Timezone: "Asia/Damascus"},
	} {
		t.Run(trigger.Cron+"/"+trigger.Timezone, func(t *testing.T) {
			adapter, err := ParseJob([]byte(executeJSON))
			require.NoError(t, err)
			adapter.Trigger = trigger
			require.NoError(t, adapter.Validate())
			native := nativeJob(t)
			native.Trigger = trigger
			require.NoError(t, native.Validate())
		})
	}
	// Constant-delay descriptors remain valid for adapter jobs only.
	adapter, err := ParseJob([]byte(executeJSON))
	require.NoError(t, err)
	adapter.Trigger = Trigger{Kind: "cron", Cron: "@every 90m"}
	require.NoError(t, adapter.Validate())
}

// A calendar date must exist in a leap year unless the explicit weekday range
// rescues it through OR matching. Hours, zones, and star spellings do not change
// calendar feasibility.
func TestCronCalendarDateProperty(t *testing.T) {
	baseNative := nativeJob(t)
	check := func(t require.TestingT, trigger Trigger, native, enabled, valid bool) {
		job, err := ParseJob([]byte(executeJSON))
		require.NoError(t, err)
		if native {
			job = baseNative
		}
		job.Trigger, job.Enabled = trigger, enabled
		err = job.Validate()
		if valid {
			require.NoError(t, err)
		} else {
			require.ErrorIs(t, err, ErrInvalid)
			require.ErrorContains(t, err, "never fires")
		}
	}
	// Keep the approved concrete counterexamples deterministic, sharing the
	// property's assertion instead of repeating its native/enabled matrix.
	for _, trigger := range []Trigger{
		{Kind: "cron", Cron: "0 0 30 2 *"},
		{Kind: "cron", Cron: "0 0 31 4 *"},
		{Kind: "cron", Cron: "0 0 31 2,4,6,9,11 *"},
		{Kind: "cron", Cron: "0 0 30-31 2 *"},
		{Kind: "cron", Cron: "0 0 30 2 ?"},
		{Kind: "cron", Cron: "0 0 30 2 *", Timezone: "Asia/Tokyo"},
		{Kind: "cron", Cron: "CRON_TZ=America/New_York 0 0 31 4 *", Timezone: "America/New_York"},
		{Kind: "cron", Cron: "CRON_TZ=Asia/Damascus 0 0 30 2 *", Timezone: "Asia/Damascus"},
	} {
		for _, native := range []bool{false, true} {
			check(t, trigger, native, false, false)
		}
	}
	for _, zone := range []string{"", "UTC", "America/New_York", "Pacific/Kiritimati"} {
		for _, native := range []bool{false, true} {
			check(t, Trigger{Kind: "cron", Cron: "0 0 29 2 *", Timezone: zone}, native, false, true)
		}
	}
	rapid.Check(t, func(t *rapid.T) {
		month := rapid.IntRange(1, 12).Draw(t, "month")
		day := rapid.IntRange(1, 31).Draw(t, "day")
		minute := rapid.IntRange(0, 59).Draw(t, "minute")
		hour := rapid.IntRange(0, 23).Draw(t, "hour")
		weekday := rapid.SampledFrom([]string{"*", "?", "*/1", "0-6"}).Draw(t, "weekday")
		zone := rapid.SampledFrom([]string{"", "UTC", "Asia/Tokyo", "America/New_York", "Asia/Damascus"}).Draw(t, "zone")
		prefix := rapid.SampledFrom([]string{"", "TZ=", "CRON_TZ="}).Draw(t, "prefix")
		native := rapid.Bool().Draw(t, "native")
		enabled := rapid.Bool().Draw(t, "enabled")
		expression := fmt.Sprintf("%d %d %d %d %s", minute, hour, day, month, weekday)
		if prefix != "" && zone != "" {
			expression = prefix + zone + " " + expression
		}
		date := time.Date(2000, time.Month(month), day, 0, 0, 0, 0, time.UTC)
		check(t, Trigger{Kind: "cron", Cron: expression, Timezone: zone}, native, enabled, date.Month() == time.Month(month) || weekday == "0-6")
	})
}

// The reference must stay a fixed UTC leap year, independent of clock or host.
func TestCronCalendarReference(t *testing.T) {
	require.Equal(t, time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), calendarReference)
	require.Same(t, time.UTC, calendarReference.Location())
}
