package cron

import (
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
		} else if schedule, err := adapterCronSchedule(def.Trigger); err == nil {
			if schedule == nil {
				status = "unsupported"
			} else if parsed, ok := schedule.(*cronparser.SpecSchedule); ok && parsed.Location == time.Local {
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
