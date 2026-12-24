package reminderssync

import (
	"encoding/json/v2"
	"fmt"
	"maps"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.kenn.io/kata/internal/db"
)

// BuildImportBatch validates one complete native snapshot and projects it into
// the shared guarded import format. Missing reminders are retained in Kata;
// absence is never interpreted as deletion or completion.
func BuildImportBatch(c Config, snapshot Snapshot, old Checkpoint, at time.Time) (db.ImportBatchParams, Checkpoint, error) {
	c, err := normalizeConfig(c)
	if err != nil {
		return db.ImportBatchParams{}, old, err
	}
	if !validTime(at) {
		return db.ImportBatchParams{}, old, fmt.Errorf("reminders observation time is invalid")
	}
	if snapshot.List.ID != c.ListID {
		return db.ImportBatchParams{}, old, fmt.Errorf("reminders snapshot belongs to a different list")
	}
	if ValidateID(snapshot.List.ID) != nil {
		return db.ImportBatchParams{}, old, fmt.Errorf("invalid Reminders list identity")
	}
	if !snapshot.Complete {
		return db.ImportBatchParams{}, old, fmt.Errorf("reminders snapshot is incomplete")
	}
	if len(snapshot.Reminders) > maxReminders {
		return db.ImportBatchParams{}, old, fmt.Errorf("reminders collection exceeds %d reminders", maxReminders)
	}
	cutoff, err := ParseSince(c.Since)
	if err != nil {
		return db.ImportBatchParams{}, old, err
	}
	at = at.UTC().Truncate(time.Millisecond)
	cp := Checkpoint{Versions: map[string]ReminderVersion{}, Published: maps.Clone(old.Published)}
	maps.Copy(cp.Versions, old.Versions)
	batch := db.ImportBatchParams{
		Source:                      c.SourceKey(),
		SourceOwnsContent:           true,
		Actor:                       "apple-reminders-sync",
		Items:                       []db.ImportItem{},
		ReconcileLabelsForUnchanged: map[string][]string{},
		ReconcileStatusForUnchanged: true,
		ImportStatusObservations:    map[string]db.IssueStatusObservation{},
	}
	seen := map[string]string{}
	serializedBytes := 0
	for _, reminder := range snapshot.Reminders {
		if err := validateReminder(c, reminder); err != nil {
			return db.ImportBatchParams{}, old, err
		}
		if cutoff != nil {
			updated := reminder.UpdatedAt
			if updated == nil {
				updated = &at
			}
			if !updated.After(*cutoff) {
				continue
			}
		}
		wire, err := json.Marshal(reminder, json.Deterministic(true))
		if err != nil {
			return db.ImportBatchParams{}, old, fmt.Errorf("cannot serialize Reminders observation")
		}
		if previous, ok := seen[reminder.ID]; ok {
			if previous != string(wire) {
				return db.ImportBatchParams{}, old, fmt.Errorf("conflicting duplicate Reminders reminder")
			}
			continue
		}
		seen[reminder.ID] = string(wire)
		hash, err := reminderContentHash(reminder)
		if err != nil {
			return db.ImportBatchParams{}, old, err
		}
		versionAt := at
		if reminder.UpdatedAt != nil {
			versionAt = reminder.UpdatedAt.UTC().Truncate(time.Millisecond)
		}
		createdAt := versionAt
		if reminder.CreatedAt != nil {
			createdAt = reminder.CreatedAt.UTC().Truncate(time.Millisecond)
		}
		if createdAt.After(versionAt) {
			createdAt = versionAt
		}
		previous, exists := cp.Versions[reminder.ID]
		if !exists {
			previous.FirstSeen = createdAt
			if previous.FirstSeen.IsZero() {
				previous.FirstSeen = versionAt
			}
		}
		// Pending recovery only describes an interrupted provider workflow; it
		// does not make unchanged source content newer. Replaying the same
		// observation must preserve any local edit made after an earlier chunk
		// committed.
		advance := !exists || previous.Hash != hash
		statusOnly := c.StatusSync == "one-way" && !advance
		if c.StatusSync == "one-way" {
			raw := reminderStatusRaw(reminder)
			batch.ImportStatusObservations["reminder:"+reminder.ID] = db.IssueStatusObservation{Raw: &raw, Version: versionAt}
		}
		previous.Hash = hash
		if advance {
			previous.Version = versionAt
			if exists && !previous.Version.After(old.Versions[reminder.ID].Version) {
				previous.Version = old.Versions[reminder.ID].Version.Add(time.Millisecond)
			}
		}
		if previous.Version.IsZero() {
			previous.Version = versionAt
		}
		cp.Versions[reminder.ID] = previous

		priority, err := mapPriority(reminder.Priority)
		if err != nil {
			return db.ImportBatchParams{}, old, err
		}
		title := strings.TrimSpace(reminder.Title)
		if title == "" {
			title = "(untitled)"
		}
		sourceTitle := title
		if c.UseTitlePrefix() {
			title = "[Apple Reminders] " + title
		}
		body, sourceBody := reminderBody(c, reminder)
		item := db.ImportItem{
			ExternalID:  "reminder:" + reminder.ID,
			Title:       title,
			SourceTitle: &sourceTitle,
			SourceBody:  &sourceBody,
			Body:        body,
			Author:      "apple-reminders-unknown",
			Status:      "open",
			CreatedAt:   previous.FirstSeen,
			UpdatedAt:   previous.Version,
			Priority:    priority,
		}
		if !c.UseTitlePrefix() {
			item.Labels = []string{"apple-reminders"}
		}
		if reminder.Completed {
			item.Status = "closed"
			item.ClosedReason = new("done")
			closedAt := previous.Version
			if statusOnly {
				closedAt = versionAt
				if closedAt.Before(previous.FirstSeen) {
					closedAt = previous.FirstSeen
				}
			}
			item.ClosedAt = new(closedAt)
		}
		if len(body) > maxReminderTextBytes {
			return db.ImportBatchParams{}, old, fmt.Errorf("reminders reminder content exceeds 1 MiB")
		}
		raw, err := json.Marshal(item)
		if err != nil {
			return db.ImportBatchParams{}, old, fmt.Errorf("cannot serialize Reminders import item")
		}
		serializedBytes += len(raw)
		if serializedBytes > maxImportItemBytes {
			return db.ImportBatchParams{}, old, fmt.Errorf("reminders import exceeds 64 MiB")
		}
		delete(cp.Published, item.ExternalID)
		batch.Items = append(batch.Items, item)
		batch.ReconcileLabelsForUnchanged[item.ExternalID] = []string{"apple-reminders"}
	}
	if len(cp.Versions) > maxReminders {
		return db.ImportBatchParams{}, old, fmt.Errorf("reminders checkpoint exceeds %d reminders", maxReminders)
	}
	checkpointRaw, err := json.Marshal(cp)
	if err != nil || len(checkpointRaw) > maxCheckpointBytes {
		return db.ImportBatchParams{}, old, fmt.Errorf("reminders checkpoint exceeds 2 MiB")
	}
	if err := db.ValidateImportBatch(batch); err != nil {
		return db.ImportBatchParams{}, old, err
	}
	return batch, cp, nil
}

func validateReminder(c Config, reminder Reminder) error {
	if ValidateID(reminder.ID) != nil || reminder.ListID != c.ListID {
		return fmt.Errorf("reminders reminder identity is missing or outside the selected list")
	}
	if reminder.Priority < 0 || reminder.Priority > 9 {
		return fmt.Errorf("unknown Reminders priority")
	}
	for _, value := range []string{reminder.Title, reminder.Notes, reminder.URL, reminder.RepeatSummary} {
		if !utf8.ValidString(value) || strings.ContainsRune(value, 0) || len(value) > maxReminderTextBytes {
			return fmt.Errorf("invalid or oversized Reminders content")
		}
	}
	for _, value := range []*time.Time{reminder.CreatedAt, reminder.UpdatedAt, reminder.DueAt, reminder.StartAt} {
		if value != nil && !validTime(*value) {
			return fmt.Errorf("reminders date is invalid")
		}
	}
	if reminder.CreatedAt != nil && reminder.UpdatedAt != nil && reminder.UpdatedAt.Before(*reminder.CreatedAt) {
		return fmt.Errorf("reminders dates are out of order")
	}
	return nil
}

func mapPriority(value int) (*int64, error) {
	switch {
	case value == 0:
		return nil, nil
	case value <= 3:
		mapped := int64(1)
		return &mapped, nil
	case value <= 6:
		mapped := int64(2)
		return &mapped, nil
	case value <= 9:
		mapped := int64(3)
		return &mapped, nil
	default:
		return nil, fmt.Errorf("unknown Reminders priority")
	}
}

func reminderStatusRaw(reminder Reminder) string {
	status := strconv.FormatBool(reminder.Completed)
	if !reminder.IsRecurring {
		return status
	}
	// A poll can miss the completed state entirely. Treat a change of the
	// scheduled occurrence as a new observation even when both are open.
	when := reminder.DueAt
	if when == nil {
		when = reminder.StartAt
	}
	if when == nil {
		return "recurring:" + status
	}
	return "recurring:" + status + ":" + when.UTC().Format(time.RFC3339Nano)
}

func reminderBody(c Config, reminder Reminder) (display, source string) {
	parts := make([]string, 0, 5)
	if reminder.Notes != "" {
		parts = append(parts, reminder.Notes)
	}
	if reminder.StartAt != nil {
		parts = append(parts, "Start: "+reminder.StartAt.UTC().Format(time.RFC3339))
	}
	if reminder.DueAt != nil {
		parts = append(parts, "Due: "+reminder.DueAt.UTC().Format(time.RFC3339))
	}
	if reminder.Priority != 0 {
		parts = append(parts, "Priority: "+strconv.Itoa(reminder.Priority))
	}
	if reminder.IsRecurring {
		summary := reminder.RepeatSummary
		if summary == "" {
			summary = "custom schedule"
		}
		parts = append(parts, "Repeats: "+summary+". Complete in Apple Reminders.")
	}
	// The attribution footer is presentation, not an edit to published notes.
	source = strings.Join(parts, "\n\n")
	link := reminder.URL
	if link == "" {
		link = "reminders://" + url.PathEscape(c.ListID) + "/" + url.PathEscape(reminder.ID)
	}
	parts = append(parts, "---\nImported from Apple Reminders: "+link)
	return strings.Join(parts, "\n\n"), source
}
