package reminderssync

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"go.kenn.io/kata/internal/issuesync"
)

// nativeCall is the narrow boundary between the Go provider and the native
// macOS EventKit implementation. It deliberately carries only one operation
// and its bounded scalar arguments; no subprocess, path, or wire envelope is
// part of the provider contract.
type nativeCallFunc func(action, listID, reminderID, title, notes string, completed bool) ([]byte, error)

// Client opens direct, in-process Reminders sessions. The call field is kept
// injectable for synthetic tests; production clients use nativeCall.
type Client struct {
	call nativeCallFunc
}

type clientSession struct {
	client *Client
	config Config
}

// NewClient constructs a direct EventKit-backed provider. Authorization and
// native access happen only when a session operation is invoked.
func NewClient() *Client {
	return &Client{call: nativeCall}
}

// ForRun validates binding scope and captures one immutable config snapshot.
func (c *Client) ForRun(ctx context.Context, input Config) (Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c == nil || c.call == nil {
		return nil, blocked("Reminders native client is unavailable")
	}
	input, err := normalizeConfig(input)
	if err != nil {
		return nil, err
	}
	return &clientSession{client: c, config: input}, nil
}

// invoke checks cancellation before and after the synchronous native call.
// The native boundary has no context parameter, so callers must not dispatch
// a call after cancellation and must classify a write interrupted afterward
// as ambiguous.
func (c *Client) invoke(ctx context.Context, action, listID, reminderID, title, notes string, completed bool) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c == nil || c.call == nil {
		return nil, nativeStatusError(errors.New("unavailable"), action)
	}
	raw, err := c.call(action, listID, reminderID, title, notes, completed)
	if err != nil {
		if ctx.Err() != nil && isWriteAction(action) {
			return nil, &issuesync.StatusError{Message: "Reminders write outcome is uncertain", Ambiguous: true}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, nativeStatusError(err, action)
	}
	if err := ctx.Err(); err != nil {
		if isWriteAction(action) {
			return nil, &issuesync.StatusError{Message: "Reminders write outcome is uncertain", Ambiguous: true}
		}
		return nil, err
	}
	return raw, nil
}

func isWriteAction(action string) bool {
	return action == "set_completed" || action == "create"
}

// nativeStatusError maps the small native error vocabulary to safe daemon
// errors. Native diagnostics never become public status text.
func nativeStatusError(err error, action string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	code := strings.TrimSpace(err.Error())
	switch code {
	case "native_build_required":
		return &issuesync.StatusError{Message: "Reminders requires a macOS build of Kata with EventKit enabled.", HTTPStatus: http.StatusNotImplemented, Blocked: true}
	case "permission_denied":
		return &issuesync.StatusError{
			Message:    "Reminders access is denied. Grant access in System Settings > Privacy & Security > Reminders for Kata, then retry.",
			HTTPStatus: http.StatusForbidden,
			Blocked:    true,
		}
	case "write_failed":
		return &issuesync.StatusError{Message: "Reminders write outcome is uncertain", Ambiguous: true}
	case "partial":
		if isWriteAction(action) {
			return &issuesync.StatusError{Message: "Reminders write outcome is uncertain", Ambiguous: true}
		}
		return blocked("Reminders returned an incomplete result")
	case "list_not_found":
		return blocked("the selected Reminders list was not found")
	case "reminder_not_found":
		return blocked("the selected Reminders reminder was not found")
	case "unsupported":
		return blocked("Reminders does not support this operation")
	case "unavailable":
		return blocked("Reminders is unavailable")
	default:
		if isWriteAction(action) {
			return &issuesync.StatusError{Message: "Reminders write outcome is uncertain", Ambiguous: true}
		}
		return blocked("Reminders is unavailable")
	}
}

func malformedNativeError(action, message string) error {
	if isWriteAction(action) {
		return &issuesync.StatusError{Message: message + "; write outcome is uncertain", Ambiguous: true}
	}
	return blocked(message)
}

func (c *Client) decode(ctx context.Context, action, listID, reminderID, title, notes string, completed bool, out any) error {
	raw, err := c.invoke(ctx, action, listID, reminderID, title, notes, completed)
	if err != nil {
		return err
	}
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return malformedNativeError(action, "Reminders returned an empty result")
	}
	if err := json.Unmarshal(raw, out, json.RejectUnknownMembers(true)); err != nil {
		return malformedNativeError(action, "Reminders returned an invalid result")
	}
	return nil
}

func (s *clientSession) Lists(ctx context.Context) ([]List, error) {
	var lists []List
	if err := s.client.decode(ctx, "lists", "", "", "", "", false, &lists); err != nil {
		return nil, err
	}
	if err := validateLists(lists); err != nil {
		return nil, err
	}
	return lists, nil
}

func (s *clientSession) List(ctx context.Context, id string) (List, error) {
	if err := ValidateID(id); err != nil {
		return List{}, blocked("invalid Reminders list identity")
	}
	lists, err := s.Lists(ctx)
	if err != nil {
		return List{}, err
	}
	for _, list := range lists {
		if list.ID == id {
			return list, nil
		}
	}
	return List{}, blocked("the selected Reminders list was not found")
}

func (s *clientSession) Snapshot(ctx context.Context, id string) (Snapshot, error) {
	var snapshot Snapshot
	if err := s.checkListScope(id); err != nil {
		return snapshot, err
	}
	if err := s.client.decode(ctx, "snapshot", id, "", "", "", false, &snapshot); err != nil {
		return snapshot, err
	}
	if snapshot.List.ID != id || !snapshot.Complete {
		return snapshot, blocked("Reminders snapshot is incomplete or outside the selected list")
	}
	if err := validateSnapshot(snapshot); err != nil {
		return Snapshot{}, err
	}
	return snapshot, nil
}

func (s *clientSession) Reminder(ctx context.Context, listID, reminderID string) (Reminder, error) {
	var reminder Reminder
	if err := s.checkReminderScope(listID, reminderID); err != nil {
		return reminder, err
	}
	if err := s.client.decode(ctx, "get", listID, reminderID, "", "", false, &reminder); err != nil {
		return reminder, err
	}
	if reminder.ID != reminderID || reminder.ListID != listID {
		return Reminder{}, blocked("Reminders returned another reminder")
	}
	if err := validateReminder(s.config, reminder); err != nil {
		return Reminder{}, err
	}
	return reminder, nil
}

var errRecurring = errors.New("complete recurring reminders in Apple Reminders")

func (s *clientSession) SetCompleted(ctx context.Context, listID, reminderID string, completed bool, admit func() error) (Reminder, error) {
	var zero Reminder
	if s.config.StatusSync != "two-way" || admit == nil {
		return zero, blocked("Reminders writes require two-way mode and admission")
	}
	current, err := s.Reminder(ctx, listID, reminderID)
	if err != nil {
		return zero, statusReadError(err)
	}
	if current.Completed == completed {
		return current, nil
	}
	if current.IsRecurring {
		return current, errRecurring
	}
	if err := admit(); err != nil {
		return zero, err
	}
	var reminder Reminder
	if err := s.client.decode(ctx, "set_completed", listID, reminderID, "", "", completed, &reminder); err != nil {
		return zero, err
	}
	if reminder.ID != reminderID || reminder.ListID != listID || reminder.Completed != completed {
		return zero, &issuesync.StatusError{Message: "Reminders completion could not be verified", Ambiguous: true}
	}
	if err := validateReminder(s.config, reminder); err != nil {
		return zero, &issuesync.StatusError{Message: "Reminders completion could not be verified", Ambiguous: true}
	}
	return reminder, nil
}

func (s *clientSession) Create(ctx context.Context, listID string, draft ReminderDraft, admit func() error) (Reminder, error) {
	var zero Reminder
	if ValidateID(listID) != nil || listID != s.config.ListID || admit == nil {
		return zero, blocked("Reminders creation requires a valid selected list and admission")
	}
	if err := validateReminderCreateRequest(listID, draft); err != nil {
		return zero, err
	}
	list, err := s.List(ctx, listID)
	if err != nil {
		return zero, statusReadError(err)
	}
	if !list.CanWrite {
		return zero, blocked("Reminders creation requires write permission for the selected list")
	}
	if err := admit(); err != nil {
		return zero, err
	}
	var reminder Reminder
	if err := s.client.decode(ctx, "create", listID, "", draft.Title, draft.Notes, false, &reminder); err != nil {
		return zero, err
	}
	if reminder.ListID != listID || ValidateID(reminder.ID) != nil {
		return zero, &issuesync.StatusError{Message: "Reminders creation could not be verified", Ambiguous: true}
	}
	if err := validateReminder(s.config, reminder); err != nil {
		return zero, &issuesync.StatusError{Message: "Reminders creation could not be verified", Ambiguous: true}
	}
	return reminder, nil
}

func (s *clientSession) checkListScope(id string) error {
	if ValidateID(id) != nil || id != s.config.ListID {
		return blocked("invalid or out-of-scope Reminders list identity")
	}
	return nil
}

func (s *clientSession) checkReminderScope(listID, reminderID string) error {
	if ValidateID(listID) != nil || ValidateID(reminderID) != nil || listID != s.config.ListID {
		return blocked("invalid or out-of-scope Reminders identity")
	}
	return nil
}

func validateReminderCreateRequest(_ string, draft ReminderDraft) error {
	if !issuesync.PublishableText(draft.Title, maxReminderTextBytes) || !issuesync.PublishableText(draft.Notes, maxReminderTextBytes) || strings.TrimSpace(draft.Title) == "" {
		return issuesync.NewPublicationValidationError(issuesync.PublicationContentInvalid)
	}
	return nil
}

func validateLists(lists []List) error {
	seen := map[string]bool{}
	for _, list := range lists {
		if ValidateID(list.ID) != nil || !utf8.ValidString(list.Name) || strings.ContainsRune(list.Name, 0) || len(list.Name) > maxReminderTextBytes {
			return blocked("invalid Reminders list response")
		}
		if seen[list.ID] {
			return blocked("duplicate Reminders list identity")
		}
		seen[list.ID] = true
	}
	return nil
}

func validateSnapshot(snapshot Snapshot) error {
	if err := validateLists([]List{snapshot.List}); err != nil {
		return err
	}
	if len(snapshot.Reminders) > maxReminders {
		return blocked("Reminders snapshot exceeds 10000 reminders")
	}
	seen := map[string]bool{}
	for _, reminder := range snapshot.Reminders {
		if err := validateReminder(Config{ListID: snapshot.List.ID}, reminder); err != nil {
			return err
		}
		if seen[reminder.ID] {
			return blocked("duplicate Reminders reminder identity")
		}
		seen[reminder.ID] = true
	}
	return nil
}

func blocked(message string) error { return &issuesync.StatusError{Message: message, Blocked: true} }
