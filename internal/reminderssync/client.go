package reminderssync

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/kata/internal/issuesync"
)

const (
	wireVersion     = 1
	maxWireRequest  = 1 << 20
	maxWireResponse = 8 << 20
)

// CommandRunner is the only process boundary used by the provider. Tests
// inject a synthetic runner; production uses a fixed, absolute helper path.
type CommandRunner func(context.Context, string, []byte) (stdout, stderr []byte, err error)

// ClientConfig configures the local helper without accepting credentials or
// arbitrary command arguments.
type ClientConfig struct {
	HelperPath string
	Run        CommandRunner
	Now        func() time.Time
	Timeout    time.Duration
}

// Client opens process-backed Reminders sessions.
type Client struct {
	cfg       ClientConfig
	configErr error
}

type clientSession struct {
	client *Client
	config Config
}

type wireRequest struct {
	Version    int    `json:"version"`
	Action     string `json:"action"`
	ListID     string `json:"list_id,omitempty"`
	ReminderID string `json:"reminder_id,omitempty"`
	Completed  *bool  `json:"completed,omitempty"`
	Title      string `json:"title,omitempty"`
	Notes      string `json:"notes,omitempty"`
}

type wireError struct {
	Code      string `json:"code"`
	Retryable bool   `json:"retryable"`
	Message   string `json:"message,omitempty"`
}

type wireResponse struct {
	Version   int        `json:"version"`
	OK        bool       `json:"ok"`
	Error     *wireError `json:"error,omitempty"`
	Lists     []List     `json:"lists,omitempty"`
	List      List       `json:"list"`
	Reminders []Reminder `json:"reminders,omitempty"`
	Complete  bool       `json:"complete"`
}

// NewClient constructs a process-backed provider. HelperPath must be absolute
// so an untrusted PATH cannot replace the native permission boundary.
func NewClient(cfg ClientConfig) *Client {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Second
	}
	if cfg.Run == nil {
		cfg.Run = runHelper
	}
	var err error
	if !filepath.IsAbs(cfg.HelperPath) || strings.TrimSpace(cfg.HelperPath) != cfg.HelperPath || strings.IndexFunc(cfg.HelperPath, unicode.IsControl) >= 0 || strings.ContainsRune(cfg.HelperPath, 0) {
		err = fmt.Errorf("reminders helper path must be absolute")
	}
	return &Client{cfg: cfg, configErr: err}
}

// ForRun validates binding scope and captures one immutable config snapshot.
func (c *Client) ForRun(ctx context.Context, input Config) (Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c == nil || c.configErr != nil {
		if c == nil {
			return nil, fmt.Errorf("reminders helper client is unavailable")
		}
		return nil, c.configErr
	}
	input, err := normalizeConfig(input)
	if err != nil {
		return nil, err
	}
	return &clientSession{client: c, config: input}, nil
}

func runHelper(ctx context.Context, path string, request []byte) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, path) // #nosec G204 -- path is daemon configuration and args are never accepted.
	cmd.Stdin = bytes.NewReader(request)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &limitedBuffer{buf: &stdout, Limit: maxWireResponse + 1}
	cmd.Stderr = &limitedBuffer{buf: &stderr, Limit: 16 << 10}
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

type limitedBuffer struct {
	buf   *bytes.Buffer
	Limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.Limit {
		remaining := b.Limit - b.buf.Len()
		if remaining > 0 {
			_, _ = b.buf.Write(p[:remaining])
		}
		return len(p), io.ErrShortBuffer
	}
	return b.buf.Write(p)
}

func (s *clientSession) call(ctx context.Context, request wireRequest) (wireResponse, error) {
	var zero wireResponse
	request.Version = wireVersion
	raw, err := json.Marshal(request, json.Deterministic(true))
	if err != nil || len(raw) > maxWireRequest {
		return zero, blocked("invalid Reminders helper request")
	}
	callCtx, cancel := context.WithTimeout(ctx, s.client.cfg.Timeout)
	defer cancel()
	stdout, _, runErr := s.client.cfg.Run(callCtx, s.client.cfg.HelperPath, raw)
	if len(stdout) > maxWireResponse {
		return zero, malformedResponseError(request.Action, "Reminders helper response is oversized")
	}
	var response wireResponse
	if len(stdout) > 0 && json.Unmarshal(stdout, &response, json.RejectUnknownMembers(true)) == nil && response.Version == wireVersion {
		if !response.OK {
			return zero, wireErrorToStatus(response.Error, request.Action)
		}
		if runErr != nil {
			return zero, helperRunError(runErr, request.Action)
		}
		return response, nil
	}
	if runErr != nil {
		return zero, helperRunError(runErr, request.Action)
	}
	return zero, malformedResponseError(request.Action, "invalid Reminders helper response")
}

func malformedResponseError(action, message string) error {
	if action == "set_completed" || action == "create" {
		return &issuesync.StatusError{Message: message + "; write outcome is uncertain", Ambiguous: true}
	}
	return blocked(message)
}

func helperRunError(err error, action string) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		if action == "set_completed" || action == "create" {
			return &issuesync.StatusError{Message: "Reminders helper write response was lost", Ambiguous: true}
		}
		return &issuesync.StatusError{Message: "Reminders helper timed out", Blocked: true}
	}
	if _, ok := errors.AsType[*exec.Error](err); ok {
		return blocked("Reminders helper is unavailable")
	}
	if action == "set_completed" || action == "create" {
		return &issuesync.StatusError{Message: "Reminders helper write response was lost", Ambiguous: true}
	}
	return blocked("Reminders helper is unavailable")
}

func wireErrorToStatus(value *wireError, action string) error {
	code := "unavailable"
	if value != nil && value.Code != "" {
		code = value.Code
	}
	switch code {
	case "write_failed", "ambiguous":
		return &issuesync.StatusError{Message: "Reminders helper write result is uncertain", Ambiguous: true}
	case "permission_denied":
		return &issuesync.StatusError{Message: "Reminders access was denied by macOS", Blocked: true}
	case "list_not_found":
		return &issuesync.StatusError{Message: "the selected Reminders list was not found", Blocked: true}
	case "reminder_not_found":
		return &issuesync.StatusError{Message: "the selected Reminders reminder was not found", Blocked: true}
	case "invalid_request":
		return &issuesync.StatusError{Message: "the Reminders helper rejected the request", Blocked: true}
	case "unsupported":
		return &issuesync.StatusError{Message: "the Reminders helper does not support this operation", Blocked: true}
	case "partial":
		return &issuesync.StatusError{Message: "the Reminders helper returned an incomplete result", Blocked: true}
	case "unavailable":
		return &issuesync.StatusError{Message: "the Reminders helper is unavailable", Blocked: true}
	default:
		if action == "set_completed" || action == "create" {
			return &issuesync.StatusError{Message: "Reminders helper write result is uncertain", Ambiguous: true}
		}
		return blocked("Reminders helper returned an invalid error")
	}
}

func (s *clientSession) Lists(ctx context.Context) ([]List, error) {
	response, err := s.call(ctx, wireRequest{Action: "lists"})
	if err != nil {
		return nil, err
	}
	if err := validateLists(response.Lists); err != nil {
		return nil, err
	}
	return response.Lists, nil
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
	return List{}, &issuesync.StatusError{Message: "Reminders list is unavailable", Blocked: true}
}

func (s *clientSession) Snapshot(ctx context.Context, id string) (Snapshot, error) {
	var zero Snapshot
	if err := ValidateID(id); err != nil || id != s.config.ListID {
		return zero, blocked("invalid or out-of-scope Reminders list identity")
	}
	response, err := s.call(ctx, wireRequest{Action: "snapshot", ListID: id})
	if err != nil {
		return zero, err
	}
	if response.List.ID != id || !response.Complete {
		return zero, blocked("Reminders snapshot is incomplete or outside the selected list")
	}
	snapshot := Snapshot{List: response.List, Reminders: response.Reminders, Complete: response.Complete}
	if err := validateSnapshot(snapshot); err != nil {
		return zero, err
	}
	return snapshot, nil
}

func (s *clientSession) Reminder(ctx context.Context, listID, reminderID string) (Reminder, error) {
	var zero Reminder
	if ValidateID(listID) != nil || ValidateID(reminderID) != nil || listID != s.config.ListID {
		return zero, blocked("invalid or out-of-scope Reminders identity")
	}
	response, err := s.call(ctx, wireRequest{Action: "get", ListID: listID, ReminderID: reminderID})
	if err != nil {
		return zero, err
	}
	reminder, err := singleReminderResponse(response, listID, "get")
	if err != nil {
		return zero, err
	}
	if reminder.ID != reminderID || reminder.ListID != listID {
		return zero, blocked("Reminders helper returned another reminder")
	}
	if err := validateReminder(s.config, reminder); err != nil {
		return zero, err
	}
	return reminder, nil
}

func (s *clientSession) SetCompleted(ctx context.Context, listID, reminderID string, completed bool, admit func() error) (Reminder, error) {
	var zero Reminder
	if s.config.StatusSync != "two-way" || admit == nil || ValidateID(listID) != nil || ValidateID(reminderID) != nil || listID != s.config.ListID {
		return zero, blocked("Reminders writes require two-way mode, valid status and admission")
	}
	current, err := s.Reminder(ctx, listID, reminderID)
	if err != nil {
		return zero, statusReadError(err)
	}
	if current.Completed == completed {
		return current, nil
	}
	if current.IsRecurring {
		return zero, blocked("Reminders recurring completion requires manual action in Reminders")
	}
	if err := admit(); err != nil {
		return zero, err
	}
	response, err := s.call(ctx, wireRequest{Action: "set_completed", ListID: listID, ReminderID: reminderID, Completed: &completed})
	if err != nil {
		return zero, err
	}
	reminder, err := singleReminderResponse(response, listID, "set_completed")
	if err != nil {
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

// Create implements the optional publication boundary. The request keeps
// fields at the top level so the signed helper can reject unsupported native
// edits before touching EventKit.
func (s *clientSession) Create(ctx context.Context, listID string, draft ReminderDraft, admit func() error) (Reminder, error) {
	var zero Reminder
	if ValidateID(listID) != nil || listID != s.config.ListID || admit == nil {
		return zero, blocked("Reminders creation requires a valid selected list and admission")
	}
	if !utf8.ValidString(draft.Title) || strings.ContainsRune(draft.Title, 0) || len(draft.Title) > maxReminderTextBytes || !utf8.ValidString(draft.Notes) || strings.ContainsRune(draft.Notes, 0) || len(draft.Notes) > maxReminderTextBytes {
		return zero, blocked("invalid or oversized Reminders publication")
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
	// Publication deliberately sends only the fields the signed helper allows.
	response, err := s.call(ctx, wireRequest{Action: "create", ListID: listID, Title: draft.Title, Notes: draft.Notes})
	if err != nil {
		return zero, err
	}
	created, err := singleReminderResponse(response, listID, "create")
	if err != nil {
		return zero, err
	}
	if created.ListID != listID || created.ID == "" {
		return zero, &issuesync.StatusError{Message: "Reminders creation could not be verified", Ambiguous: true}
	}
	if err := validateReminder(s.config, created); err != nil {
		return zero, &issuesync.StatusError{Message: "Reminders creation could not be verified", Ambiguous: true}
	}
	return created, nil
}

func singleReminderResponse(response wireResponse, listID, action string) (Reminder, error) {
	if !response.Complete {
		return Reminder{}, malformedResponseError(action, "Reminders helper response is incomplete")
	}
	if response.List.ID != listID {
		return Reminder{}, malformedResponseError(action, "Reminders helper response is outside the selected list")
	}
	if err := validateLists([]List{response.List}); err != nil {
		return Reminder{}, malformedResponseError(action, "Reminders helper response contains an invalid list")
	}
	if len(response.Reminders) != 1 {
		return Reminder{}, malformedResponseError(action, "Reminders helper response must contain exactly one reminder")
	}
	return response.Reminders[0], nil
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
		if seen[reminder.ID] {
			return blocked("duplicate Reminders reminder identity")
		}
		seen[reminder.ID] = true
	}
	return nil
}

func blocked(message string) error { return &issuesync.StatusError{Message: message, Blocked: true} }
