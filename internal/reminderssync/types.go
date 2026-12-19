// Package reminderssync imports one Apple Reminders list and delivers explicit
// completion intent through a daemon-local helper.
package reminderssync

import (
	"context"
	"time"

	"go.kenn.io/kata/internal/db"
)

// Config contains only operator-selected, non-secret settings. The helper path
// belongs to daemon configuration and is never persisted in a binding.
type Config struct {
	ListID      string `json:"list_id"`
	StatusSync  string `json:"status_sync,omitempty"`
	Since       string `json:"since,omitempty"`
	TitlePrefix *bool  `json:"title_prefix"`
}

// SourceKey identifies the selected external Reminders list.
func (c Config) SourceKey() string { return "reminders:" + c.ListID }

// RemoteID records the immutable native list identity.
func (c Config) RemoteID() string { return c.ListID }

// UseTitlePrefix defaults imported titles to source-attributed presentation.
func (c Config) UseTitlePrefix() bool { return c.TitlePrefix == nil || *c.TitlePrefix }

// List is a native Reminders list and its current write policy.
type List struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	CanWrite bool   `json:"can_write"`
}

// Reminder is the bounded public observation returned by the helper. Dates
// are optional because Reminders allows reminders without a due date.
type Reminder struct {
	ID          string     `json:"id"`
	ListID      string     `json:"list_id"`
	Title       string     `json:"title"`
	Notes       string     `json:"notes"`
	Completed   bool       `json:"completed"`
	Priority    int        `json:"priority"`
	DueAt       *time.Time `json:"due_at,omitempty"`
	StartAt     *time.Time `json:"start_at,omitempty"`
	IsRecurring bool       `json:"is_recurring"`
	CreatedAt   *time.Time `json:"created_at,omitempty"`
	UpdatedAt   *time.Time `json:"updated_at,omitempty"`
	URL         string     `json:"url,omitempty"`
	// observedAt is assigned by the Go adapter and never crosses the helper
	// boundary. It dates observations that do not have a native modification
	// timestamp.
	observedAt time.Time
}

// Snapshot is one complete, list-scoped native read. An incomplete response is
// never treated as an empty list.
type Snapshot struct {
	List      List       `json:"list"`
	Reminders []Reminder `json:"reminders"`
	Complete  bool       `json:"complete"`
}

// Fetcher opens a daemon-local native session for one binding run.
type Fetcher interface {
	ForRun(context.Context, Config) (Session, error)
}

// Session is the provider-neutral Reminders boundary. Implementations may use
// EventKit directly or a signed local helper; the adapter never sees secrets or
// platform-specific types.
type Session interface {
	Lists(context.Context) ([]List, error)
	List(context.Context, string) (List, error)
	Snapshot(context.Context, string) (Snapshot, error)
	Reminder(context.Context, string, string) (Reminder, error)
}

// StatusSession adds guarded completion/reopen writes to a native session.
type StatusSession interface {
	Session
	SetCompleted(context.Context, string, string, bool, func() error) (Reminder, error)
}

// PublishSession is the optional native boundary used by the publication
// workflow. It is deliberately separate from Session so read-only adapters and
// old helpers cannot accidentally gain creation authority.
type PublishSession interface {
	StatusSession
	Create(context.Context, string, ReminderDraft, func() error) (Reminder, error)
}

// ReminderDraft is the intentionally small publication surface. Native fields
// outside title and notes remain untouched.
type ReminderDraft struct {
	Title string `json:"title"`
	Notes string `json:"notes,omitempty"`
}

const (
	checkpointKey        = db.IssueSyncProviderCheckpointKey
	maxReminders         = 10000
	maxCheckpointBytes   = 2 << 20
	maxReminderTextBytes = 1 << 20
	maxImportItemBytes   = 64 << 20
)
