package db

import (
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/teammate"
)

// CronObservationLimit bounds a complete run observation or event in bytes.
const CronObservationLimit = 96 * 1024

// validateCronRunLabel admits a teammate or executor label. Run filters use
// the same rule, so every stored label stays selectable.
func validateCronRunLabel(label string) error {
	if strings.TrimSpace(label) == "" || len(label) > 256 || !utf8.ValidString(label) {
		return fmt.Errorf("%w: invalid run label", cron.ErrInvalid)
	}
	return nil
}

func validateCronRunTeammate(name string) error {
	if err := validateCronRunLabel(name); err != nil {
		return err
	}
	if err := teammate.Validate(name); err != nil {
		return fmt.Errorf("%w: %v", cron.ErrInvalid, err)
	}
	return nil
}

func validateCronRunStatus(status string) error {
	switch status {
	case "running", "succeeded", "failed", "cancelled", "unknown", "skipped":
		return nil
	}
	return fmt.Errorf("%w: unknown run status", cron.ErrInvalid)
}

// ValidateCronRun checks a run before a store writes it.
func ValidateCronRun(value CronRun) error {
	if !CronUID(value.UID) || value.ProjectID <= 0 || strings.TrimSpace(value.Actor) == "" || len(value.Actor) > 256 || !utf8.ValidString(value.Actor) {
		return fmt.Errorf("%w: invalid run identity", cron.ErrInvalid)
	}
	for _, pair := range [][2]*string{{value.JobUID, value.DefinitionEventUID}, {value.WorkflowUID, value.WorkflowDefinitionEventUID}} {
		if (pair[0] == nil) != (pair[1] == nil) {
			return fmt.Errorf("%w: definition UID and event UID must be paired", cron.ErrInvalid)
		}
		if pair[0] != nil && (!CronUID(*pair[0]) || !CronUID(*pair[1])) {
			return fmt.Errorf("%w: invalid definition reference", cron.ErrInvalid)
		}
	}
	if value.JobUID == nil && value.WorkflowUID == nil {
		return fmt.Errorf("%w: a job or workflow reference is required", cron.ErrInvalid)
	}
	if value.IssueUID != nil && !CronUID(*value.IssueUID) {
		return fmt.Errorf("%w: invalid issue reference", cron.ErrInvalid)
	}
	if value.OccurrenceKey != nil && (!utf8.ValidString(*value.OccurrenceKey) || utf8.RuneCountInString(*value.OccurrenceKey) < 1 || utf8.RuneCountInString(*value.OccurrenceKey) > 1024) {
		return fmt.Errorf("%w: invalid occurrence key", cron.ErrInvalid)
	}
	// The executor label goes first: a teammate that fails only the handle
	// rule must not hide an invalid executor label. A teammate that fails the
	// label rule reports the same error either way.
	if value.ExecutorLabel != nil {
		if err := validateCronRunLabel(*value.ExecutorLabel); err != nil {
			return err
		}
	}
	if value.Teammate != nil {
		if err := validateCronRunTeammate(*value.Teammate); err != nil {
			return err
		}
	}
	if err := validateCronRunStatus(value.Status); err != nil {
		return err
	}
	if value.Status == "skipped" {
		switch {
		case value.IssueUID != nil:
			return fmt.Errorf("%w: a skipped run cannot reference an issue", cron.ErrInvalid)
		case value.StartedAt != nil:
			return fmt.Errorf("%w: a skipped run cannot have started", cron.ErrInvalid)
		case value.EndedAt == nil:
			return fmt.Errorf("%w: a skipped run requires an end time", cron.ErrInvalid)
		}
	}
	summary, err := json.Marshal(value.Summary)
	if err != nil {
		return err
	}
	if _, err = cron.ParseSummary(summary); err != nil {
		return err
	}
	for _, at := range []*time.Time{value.StartedAt, value.EndedAt} {
		if at != nil && (at.IsZero() || at.UTC().Year() < 0 || at.UTC().Year() > 9999) {
			return fmt.Errorf("%w: invalid evidence timestamp", cron.ErrInvalid)
		}
	}
	if value.StartedAt != nil && value.EndedAt != nil && value.EndedAt.Before(*value.StartedAt) {
		return fmt.Errorf("%w: end precedes start", cron.ErrInvalid)
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(encoded) > CronObservationLimit {
		return fmt.Errorf("%w: run observation exceeds byte limit", cron.ErrInvalid)
	}
	return nil
}

// CronRunCreatedAtFormat stores run creation instants in UTC at a fixed
// nanosecond width, so text order is time order and the project/job time
// indexes serve history pages directly. Both schemas enforce this width.
const CronRunCreatedAtFormat = "2006-01-02T15:04:05.000000000Z"

// CronRunStatusFinal reports a status change that skipped runs forbid: a run
// is skipped from its creation and stays so, so no existing run becomes
// skipped and a skipped run never takes another status.
func CronRunStatusFinal(from, to string) bool {
	return from != to && (from == "skipped" || to == "skipped")
}
