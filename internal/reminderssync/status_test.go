package reminderssync

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

type statusBatchFetcher struct{ session *statusBatchSession }

func (f *statusBatchFetcher) ForRun(context.Context, Config) (Session, error) { return f.session, nil }

type statusBatchSession struct {
	list          List
	reminders     map[string]Reminder
	snapshotCalls int
	reminderCalls int
	setCalls      int
	complete      bool
}

func (s *statusBatchSession) Lists(context.Context) ([]List, error)      { return []List{s.list}, nil }
func (s *statusBatchSession) List(context.Context, string) (List, error) { return s.list, nil }
func (s *statusBatchSession) Snapshot(context.Context, string) (Snapshot, error) {
	s.snapshotCalls++
	items := make([]Reminder, 0, len(s.reminders))
	for _, reminder := range s.reminders {
		items = append(items, reminder)
	}
	return Snapshot{List: s.list, Reminders: items, Complete: s.complete}, nil
}
func (s *statusBatchSession) Reminder(_ context.Context, _, id string) (Reminder, error) {
	s.reminderCalls++
	reminder, ok := s.reminders[id]
	if !ok {
		return Reminder{}, blocked("missing fixture reminder")
	}
	return reminder, nil
}
func (s *statusBatchSession) SetCompleted(ctx context.Context, listID, id string, completed bool, admit func() error) (Reminder, error) {
	s.setCalls++
	// A real session performs a fresh read before admission and returns a
	// verified readback. Keep that property in this fixture so the test cannot
	// accidentally pass by using the sweep cache for writes.
	current, err := s.Reminder(ctx, listID, id)
	if err != nil {
		return Reminder{}, err
	}
	if err := admit(); err != nil {
		return Reminder{}, err
	}
	current.Completed = completed
	s.reminders[id] = current
	return current, nil
}

func statusBatchBinding(t *testing.T) db.IssueSyncBinding {
	t.Helper()
	raw, err := EncodeConfig(Config{ListID: "list-1", StatusSync: "two-way"})
	require.NoError(t, err)
	return db.IssueSyncBinding{Provider: "apple-reminders", SourceKey: "apple-reminders:list-1", RemoteID: "list-1", Config: raw}
}

func statusBatchFixture() *statusBatchSession {
	updated := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	return &statusBatchSession{
		list:     List{ID: "list-1", Name: "Work", CanWrite: true},
		complete: true,
		reminders: map[string]Reminder{
			"r-open": {ID: "r-open", ListID: "list-1", Title: "Open", UpdatedAt: &updated},
			"r-done": {ID: "r-done", ListID: "list-1", Title: "Done", Completed: true, UpdatedAt: &updated},
		},
	}
}

func statusBatchMapping(id string) db.IssueStatusMapping {
	return db.IssueStatusMapping{Mapping: db.ImportMapping{ID: 1, ExternalID: "reminder:" + id}}
}

func openStatusBatchRun(t *testing.T, session *statusBatchSession) issuesync.StatusRun {
	t.Helper()
	run, err := NewAdapter(nil, &statusBatchFetcher{session: session}).OpenStatus(t.Context(), statusBatchBinding(t), time.Now().UTC())
	require.NoError(t, err)
	return run
}

func TestStatusRunBatchesOrdinaryReads(t *testing.T) {
	session := statusBatchFixture()
	run := openStatusBatchRun(t, session)
	mappings := []db.IssueStatusMapping{statusBatchMapping("r-open"), statusBatchMapping("r-done")}

	open, err := run.ReadStatus(t.Context(), mappings[0])
	require.NoError(t, err)
	done, err := run.ReadStatus(t.Context(), mappings[1])
	require.NoError(t, err)
	require.Equal(t, "open", open.Status)
	require.Equal(t, "closed", done.Status)
	require.Equal(t, 1, session.snapshotCalls)
	require.Zero(t, session.reminderCalls, "ordinary sweep reads use the complete snapshot map")
}

func TestStatusRunMissingOrPartialSnapshotFailsClosed(t *testing.T) {
	for _, name := range []string{"missing", "partial"} {
		t.Run(name, func(t *testing.T) {
			session := statusBatchFixture()
			if name == "missing" {
				delete(session.reminders, "r-done")
			} else {
				session.complete = false
			}
			run := openStatusBatchRun(t, session)
			_, err := run.ReadStatus(t.Context(), statusBatchMapping("r-done"))
			require.Error(t, err)
			require.Equal(t, 1, session.snapshotCalls)
			require.Zero(t, session.reminderCalls, "missing/partial scans never fall back to an item read")
		})
	}
}

func TestStatusRunInvalidatesSnapshotAfterVerifiedWrite(t *testing.T) {
	session := statusBatchFixture()
	run := openStatusBatchRun(t, session)
	mapping := statusBatchMapping("r-open")
	_, err := run.ReadStatus(t.Context(), mapping)
	require.NoError(t, err)
	_, err = run.WriteStatus(t.Context(), mapping, "closed", func() error { return nil })
	require.NoError(t, err)
	require.Equal(t, 1, session.setCalls)
	require.Equal(t, 1, session.reminderCalls, "writes keep the fresh per-item read path")

	observation, err := run.ReadStatus(t.Context(), mapping)
	require.NoError(t, err)
	require.Equal(t, "closed", observation.Status)
	require.Equal(t, 2, session.snapshotCalls, "post-write ordinary reads fetch a fresh snapshot")
}
