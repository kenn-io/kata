package reminderssync

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

// OpenPublish captures a provider session for the configured Reminders list.
// The native session is intentionally asserted to PublishSession here rather
// than extending Session: a read-only native session must not acquire create
// authority merely because it can import a list.
func (a *Adapter) OpenPublish(ctx context.Context, b db.IssueSyncBinding) (issuesync.PublishSession, error) {
	if a.fetcher == nil {
		return nil, fmt.Errorf("reminders publishing requires a fetcher")
	}
	c, err := DecodeConfig(b.Config)
	if err != nil {
		return nil, issuesync.NewPublicationValidationError(issuesync.PublicationBindingInvalid)
	}
	if b.Provider != "apple-reminders" || b.RemoteID != c.RemoteID() || b.SourceKey != c.SourceKey() {
		return nil, issuesync.NewPublicationValidationError(issuesync.PublicationBindingInvalid)
	}
	session, err := a.fetcher.ForRun(ctx, c)
	if err != nil {
		return nil, err
	}
	publisher, ok := session.(PublishSession)
	if !ok {
		return nil, fmt.Errorf("reminders session does not support publishing")
	}
	list, err := publisher.List(ctx, c.ListID)
	if err != nil {
		return nil, err
	}
	if list.ID != c.ListID {
		return nil, issuesync.NewPublicationValidationError(issuesync.PublicationDestinationUnavailable)
	}
	return &remindersPublishSession{session: publisher, config: c}, nil
}

type remindersPublishSession struct {
	session PublishSession
	config  Config
}

func (s *remindersPublishSession) Create(ctx context.Context, issue db.Issue, admit func(context.Context) error) (db.IssuePublicationRemote, error) {
	var zero db.IssuePublicationRemote
	if strings.TrimSpace(issue.Title) == "" {
		return zero, issuesync.NewPublicationValidationError(issuesync.PublicationContentInvalid)
	}
	draft := ReminderDraft{Title: issue.Title, Notes: issue.Body}
	if err := validateReminderCreateRequest(s.config.ListID, draft); err != nil {
		return zero, err
	}
	list, err := s.session.List(ctx, s.config.ListID)
	if err != nil {
		return zero, err
	}
	if list.ID != s.config.ListID {
		return zero, issuesync.NewPublicationValidationError(issuesync.PublicationDestinationUnavailable)
	}
	if !list.CanWrite {
		return zero, issuesync.NewPublicationValidationError(issuesync.PublicationWritePermissionRequired)
	}
	item, err := s.session.Create(ctx, s.config.ListID, draft, func() error { return admit(ctx) })
	if err != nil {
		if identityErr := validateReminderIdentity(item, s.config.ListID); identityErr == nil {
			return reminderPublicationObservation(item), err
		}
		return zero, err
	}
	if err := validateReminderIdentity(item, s.config.ListID); err != nil {
		return zero, err
	}
	if item.Completed {
		return reminderPublicationObservation(item), fmt.Errorf("reminders created reminder is completed")
	}
	return reminderPublicationObservation(item), nil
}

func (s *remindersPublishSession) ReadCreated(ctx context.Context, identity db.IssuePublicationRemote) (db.IssuePublicationRemote, error) {
	var zero db.IssuePublicationRemote
	id := strings.TrimPrefix(identity.ExternalID, "reminder:")
	if err := ValidateID(id); err != nil {
		return zero, fmt.Errorf("reminders adoption requires a reminder ID")
	}
	item, err := s.session.Reminder(ctx, s.config.ListID, id)
	if err != nil {
		return zero, err
	}
	if item.ID != id {
		return zero, issuesync.NewPublicationValidationError(issuesync.PublicationDestinationUnavailable)
	}
	if err := validateReminderIdentity(item, s.config.ListID); err != nil {
		return zero, err
	}
	return reminderPublicationObservation(item), nil
}

func validateReminderIdentity(item Reminder, listID string) error {
	if ValidateID(item.ID) != nil || ValidateID(item.ListID) != nil || item.ListID != listID {
		return issuesync.NewPublicationValidationError(issuesync.PublicationDestinationUnavailable)
	}
	if err := validateReminder(Config{ListID: listID}, item); err != nil {
		return issuesync.NewPublicationValidationError(issuesync.PublicationContentInvalid)
	}
	return nil
}

func reminderPublicationObservation(item Reminder) db.IssuePublicationRemote {
	status := "open"
	rawStatus := reminderStatusRaw(item)
	if item.Completed {
		status = "closed"
	}
	version := item.UpdatedAt
	if version == nil {
		observed := item.observedAt
		if observed.IsZero() {
			observed = time.Now().UTC().Truncate(time.Millisecond)
		}
		version = &observed
	}
	remote := db.IssuePublicationRemote{
		ExternalID: "reminder:" + item.ID,
		// Publication sends only title and notes. An unassigned reminder
		// without a priority must leave both native fields intact.
		SourceSnapshot: &db.SourceSnapshot{
			Title: &item.Title, Body: &item.Notes, Assignee: new(""), State: new("open"),
		},
		Locator:   item.ID,
		URL:       item.URL,
		Status:    status,
		RawStatus: &rawStatus,
		Version:   version.UTC().Truncate(time.Millisecond),
		// A recovered completion must reach the first import as a new
		// observation, even when EventKit supplies a modification date.
		ObservationOnly: item.UpdatedAt == nil || item.Completed,
	}
	if item.UpdatedAt != nil {
		updated := item.UpdatedAt.UTC().Truncate(time.Millisecond)
		remote.SourceUpdatedAt = &updated
	}
	if item.Completed {
		remote.ClosedReason = "done"
	}
	return remote
}

var _ issuesync.PublishAdapter = (*Adapter)(nil)
var _ issuesync.PublishSession = (*remindersPublishSession)(nil)
