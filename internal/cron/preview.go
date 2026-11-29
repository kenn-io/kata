package cron

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"time"

	cronparser "github.com/netresearch/go-cron"
)

// PreviewParent contains the observed parent state and its decoded checkpoint.
type PreviewParent struct {
	Open     bool
	Progress *RecurringProgress
}

// JobPreview is a saved job's next instants and their availability.
type JobPreview struct {
	Status string
	Times  []time.Time
}

// adapterCronKnownSchedule returns the parsed schedule and whether Kata knows
// its timezone. Expressions using time.Local depend on the adapter's host
// timezone, so neither saved previews nor unsaved validation invent instants.
func adapterCronKnownSchedule(trigger Trigger) (schedule cronparser.Schedule, knownZone bool, err error) {
	schedule, err = adapterCronSchedule(trigger)
	if err != nil || schedule == nil {
		return schedule, false, err
	}
	if parsed, ok := schedule.(*cronparser.SpecSchedule); ok && parsed.Location == time.Local {
		return schedule, false, nil
	}
	return schedule, true, nil
}

// PreviewJob applies the same availability rules to every saved-job preview.
func PreviewJob(def JobDefinition, parent *PreviewParent, after time.Time, count int) (JobPreview, error) {
	status := ""
	var progress RecurringProgress
	if !def.Enabled {
		status = "paused"
	} else if IsRecurringIssueJob(def) {
		if parent == nil || parent.Progress == nil {
			status = "unavailable"
		} else if !parent.Open {
			status = "parent_closed"
		} else {
			progress = *parent.Progress
		}
	} else if def.Trigger.Kind != "once" {
		if def.Trigger.Kind != "cron" {
			status = "unsupported"
		} else if schedule, knownZone, err := adapterCronKnownSchedule(def.Trigger); err == nil {
			if schedule == nil {
				status = "unsupported"
			} else if !knownZone {
				status = "unavailable"
			}
		}
	}
	if status != "" {
		if err := def.ValidateVersion(); err != nil {
			return JobPreview{}, err
		}
		return JobPreview{Status: status}, nil
	}
	occurrences, err := RecurringOccurrences(def, progress, after, count)
	if err != nil {
		return JobPreview{}, err
	}
	status = "ready"
	if len(occurrences) == 0 {
		status = "exhausted"
	}
	return JobPreview{Status: status, Times: occurrences}, nil
}
// PreviewControls carries root policy outside a job definition that changes
// when the job delivers: a project pause and the job's effective discard
// cutoff.
type PreviewControls struct {
	ProjectPaused   bool
	Passover        *time.Time
	PassoverInvalid bool
}

// PreviewControlledJob previews a saved job the way dispatch and admission see
// it. A paused project delivers nothing, an unreadable cutoff blocks the job,
// and a cutoff skips every instant at or before it.
func PreviewControlledJob(def JobDefinition, parent *PreviewParent, controls PreviewControls, after time.Time, count int) (JobPreview, error) {
	if def.Enabled && (controls.ProjectPaused || controls.PassoverInvalid) {
		if err := def.ValidateVersion(); err != nil {
			return JobPreview{}, err
		}
		if controls.ProjectPaused {
			return JobPreview{Status: "project_paused"}, nil
		}
		return JobPreview{Status: "unavailable"}, nil
	}
	if def.Enabled && controls.Passover != nil {
		if IsRecurringIssueJob(def) {
			if parent != nil && parent.Progress != nil {
				applied, err := ApplyPassover(*parent.Progress, controls.Passover.UTC())
				if err != nil {
					return JobPreview{}, err
				}
				parent = &PreviewParent{Open: parent.Open, Progress: &applied}
			}
		} else if controls.Passover.After(after) {
			after = *controls.Passover
		}
	}
	return PreviewJob(def, parent, after, count)
}

// Normalize returns the document a typed write persists, retaining decoded
// values on validation failure and returning no document on decode failure.
func Normalize[T interface{ Validate() error }](raw []byte, decode func([]byte) (T, error)) (T, jsontext.Value, error) {
	var zero T
	if jsontext.Value(raw).Kind() != '{' {
		return zero, nil, invalid("definition must be a JSON object")
	}
	value, err := decode(raw)
	if err != nil {
		return zero, nil, err
	}
	normalized, err := json.Marshal(value)
	if err != nil {
		return value, nil, err
	}
	return value, normalized, value.Validate()
}

// ScheduleFire gives one instant and its representation in the trigger zone.
type ScheduleFire struct {
	At    time.Time `json:"at"`
	Local string    `json:"local"`
}

// SchedulePreview describes hypothetical trigger times, not dispatch promises.
type SchedulePreview struct {
	Delivery   string                `json:"delivery"`
	Basis      string                `json:"basis"`
	Zone       string                `json:"zone"`
	From       time.Time             `json:"from"`
	Next       []ScheduleFire        `json:"next"`
	Collisions *ValidationCollisions `json:"collisions,omitempty"`
}

// PreviewSchedule uses native progress when supplied, otherwise models creation
// at from. Callers bound count and validate the job and retained progress before previewing.
// Paused jobs show the same hypothetical instants as enabled jobs.
func PreviewSchedule(job JobDefinition, stored *RecurringProgress, from time.Time, count int) (SchedulePreview, error) {
	if _, err := from.UTC().MarshalText(); err != nil {
		return SchedulePreview{}, invalid("from must represent an RFC3339 UTC instant")
	}
	zone := TriggerLocation(job.Trigger)
	out := SchedulePreview{Delivery: "adapter", Basis: "none", Zone: zone.String(), From: from.UTC(), Next: []ScheduleFire{}}
	var progress RecurringProgress
	switch {
	case IsRecurringIssueJob(job):
		out.Delivery, out.Basis = "daemon", "fresh_anchor"
		progress = NewRecurringProgress(from)
		if stored != nil {
			progress, out.Basis = *stored, "stored_progress"
		}
	case job.Trigger.Kind == "interval":
		out.Basis = "adapter_defined"
	case job.Trigger.Kind == "cron":
		out.Basis = "adapter_trigger"
		schedule, knownZone, err := adapterCronKnownSchedule(job.Trigger)
		if err != nil {
			return out, err
		}
		if schedule == nil || !knownZone {
			out.Basis = "adapter_defined"
			return out, nil
		}
	case job.Trigger.Kind == "once":
		out.Basis = "adapter_trigger"
	}
	job.Enabled = true
	times, err := recurringOccurrences(job, progress, from, count)
	if err != nil {
		return out, err
	}
	for _, at := range times {
		if _, err := at.UTC().MarshalText(); err != nil {
			continue
		}
		local, err := at.In(zone).MarshalText()
		if err != nil {
			// A UTC instant near a year boundary may fall outside RFC3339's
			// representable years in the trigger zone.
			continue
		}
		out.Next = append(out.Next, ScheduleFire{At: at, Local: string(local)})
	}
	return out, nil
}
