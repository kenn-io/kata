package linearsync

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/issuesync"
)

type adapterSource struct {
	items       []Issue
	scope       Scope
	states      []State
	writes      int
	statusReads int
	contentErr  error
	statusErr   error
	duringWrite func()
}

func (s *adapterSource) ForRun(ctx context.Context, _ Config) (Session, error) { return s, ctx.Err() }
func (s *adapterSource) Scope(ctx context.Context, _ Config) (Scope, error) {
	return s.scope, ctx.Err()
}
func (s *adapterSource) States(ctx context.Context, _ Config) ([]State, error) {
	return s.states, ctx.Err()
}
func (s *adapterSource) Issues(ctx context.Context, _ Config) ([]Issue, error) {
	if s.contentErr != nil {
		return nil, s.contentErr
	}
	return s.items, ctx.Err()
}
func (s *adapterSource) Comments(ctx context.Context, _ Config, _ []string) ([]Comment, error) {
	return nil, ctx.Err()
}
func (s *adapterSource) ReadStatus(_ context.Context, _ Config, id string) (issuesync.StatusObservation, error) {
	s.statusReads++
	if s.statusErr != nil {
		return issuesync.StatusObservation{}, s.statusErr
	}
	for _, i := range s.items {
		if i.ID == id {
			typ := ""
			for _, state := range s.states {
				if state.ID == i.StateID {
					typ = state.Type
					break
				}
			}
			if typ == "" {
				return issuesync.StatusObservation{}, fmt.Errorf("missing workflow state")
			}
			status, reason, at, err := issueStatus(i, typ)
			obs := issuesync.StatusObservation{RawStatus: &i.StateID, Status: status, ClosedAt: at, Version: i.UpdatedAt}
			if reason != nil {
				obs.ClosedReason = *reason
			}
			return obs, err
		}
	}
	return issuesync.StatusObservation{}, fmt.Errorf("missing issue")
}
func (s *adapterSource) WriteStatus(ctx context.Context, c Config, id, desired string, admit func() error) (issuesync.StatusObservation, error) {
	obs, err := s.ReadStatus(ctx, c, id)
	if err != nil || obs.Status == desired {
		return obs, err
	}
	if err := admit(); err != nil {
		return issuesync.StatusObservation{}, err
	}
	s.writes++
	for n := range s.items {
		if s.items[n].ID == id {
			state := stateID
			if desired == "closed" {
				state = closedStateID
			}
			s.items[n].StateID = state
			s.items[n].UpdatedAt = s.items[n].UpdatedAt.Add(time.Minute)
		}
	}
	if s.duringWrite != nil {
		s.duringWrite()
	}
	return s.ReadStatus(ctx, c, id)
}
func newSource() *adapterSource {
	return &adapterSource{scope: Scope{WorkspaceID: workspaceID, TeamID: teamID, Name: "Example team"}, states: []State{{ID: stateID, Type: "unstarted"}, {ID: closedStateID, Type: "completed"}}, items: []Issue{testIssue()}}
}
func adapterStore(t *testing.T) *sqlitestore.Store {
	t.Helper()
	t.Setenv("KATA_HOME", t.TempDir())
	s, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	return s
}
func adapterBinding(t *testing.T, s db.Storage, c Config) db.IssueSyncBinding {
	t.Helper()
	p, err := s.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	raw, err := EncodeConfig(c)
	require.NoError(t, err)
	b, err := s.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{ProjectID: p.ID, Provider: "linear", SourceKey: c.SourceKey(), RemoteID: c.RemoteID(), DisplayName: "Example team", Config: raw, IntervalSeconds: 300})
	require.NoError(t, err)
	return b
}
func mappedIssue(t *testing.T, s db.Storage, b db.IssueSyncBinding, id string) db.Issue {
	t.Helper()
	m, err := s.ImportMappingBySource(t.Context(), b.ProjectID, b.SourceKey, "issue", "issue:"+id)
	require.NoError(t, err)
	i, err := s.IssueByID(t.Context(), *m.IssueID)
	require.NoError(t, err)
	return i
}
func pendingCount(t *testing.T, s *sqlitestore.Store, b db.IssueSyncBinding) int {
	t.Helper()
	var count int
	require.NoError(t, s.QueryRowContext(t.Context(), `SELECT count(*) FROM import_mappings WHERE source=$1 AND pending_event_uid IS NOT NULL`, b.SourceKey).Scan(&count))
	return count
}

func TestRunnerReplayLatestIntentAndContentFailure(t *testing.T) {
	ctx := t.Context()
	store := adapterStore(t)
	b := adapterBinding(t, store, statusConfig())
	source := newSource()
	runner := NewRunner(RunnerConfig{Store: store, Fetcher: source})
	result, err := runner.RunOnce(ctx, b.ID)
	require.NoError(t, err)
	require.Equal(t, 1, result.Import.Created)
	result, err = runner.RunOnce(ctx, b.ID)
	require.NoError(t, err)
	require.Equal(t, 1, result.Import.Unchanged)
	require.Zero(t, source.writes)
	issue := mappedIssue(t, store, b, issueID)
	_, _, _, err = store.CloseIssueWithEvents(ctx, issue.ID, "done", "worker", "Completed mapped task", nil)
	require.NoError(t, err)
	require.Equal(t, 1, pendingCount(t, store, b))
	source.duringWrite = func() {
		source.duringWrite = nil
		_, _, _, err := store.ReopenIssue(ctx, issue.ID, "worker")
		require.NoError(t, err)
	}
	_, err = runner.RunOnce(ctx, b.ID)
	require.NoError(t, err)
	require.Equal(t, 1, pendingCount(t, store, b))
	require.Equal(t, "open", mappedIssue(t, store, b, issueID).Status)
	source.contentErr = fmt.Errorf("content unavailable")
	_, err = NewRunner(RunnerConfig{Store: store, Fetcher: source}).RunOnce(ctx, b.ID)
	require.Error(t, err)
	require.Equal(t, 2, source.writes)
	require.Zero(t, pendingCount(t, store, b))
	require.Equal(t, stateID, source.items[0].StateID)
	source.items[0].StateID = closedStateID
	source.items[0].UpdatedAt = source.items[0].UpdatedAt.Add(time.Minute)
	_, err = runner.RunOnce(ctx, b.ID)
	require.Error(t, err)
	require.Equal(t, "closed", mappedIssue(t, store, b, issueID).Status)
	require.Zero(t, pendingCount(t, store, b))
	require.Equal(t, 2, source.writes)
}
func TestRunnerRestartBeyondStatusPageAndBlockedMapping(t *testing.T) {
	ctx := t.Context()
	store := adapterStore(t)
	b := adapterBinding(t, store, statusConfig())
	source := newSource()
	source.items = nil
	for n := range 101 {
		i := testIssue()
		i.ID = fmt.Sprintf("%08x-1111-4111-8111-111111111111", n+1)
		i.Identifier = fmt.Sprintf("EX-%d", n+1)
		source.items = append(source.items, i)
	}
	_, err := NewRunner(RunnerConfig{Store: store, Fetcher: source}).RunOnce(ctx, b.ID)
	require.NoError(t, err)
	for _, row := range source.items {
		i := mappedIssue(t, store, b, row.ID)
		_, _, _, err := store.CloseIssueWithEvents(ctx, i.ID, "done", "worker", "Completed mapped task", nil)
		require.NoError(t, err)
	}
	require.Equal(t, 101, pendingCount(t, store, b))
	for range 3 {
		_, err := NewRunner(RunnerConfig{Store: store, Fetcher: source}).RunOnce(ctx, b.ID)
		require.NoError(t, err)
	}
	require.Zero(t, pendingCount(t, store, b))
	require.Equal(t, 101, source.writes)
	source.statusErr = &issuesync.StatusError{Message: "mapped issue archived", Blocked: true}
	source.contentErr = fmt.Errorf("content unavailable")
	_, err = NewRunner(RunnerConfig{Store: store, Fetcher: source}).RunOnce(ctx, b.ID)
	require.Error(t, err)
	require.Equal(t, "closed", mappedIssue(t, store, b, source.items[0].ID).Status)
	require.Equal(t, 101, source.writes)
}

// Contract: a fixture API can prove import and binary writeback without live credentials.
func TestClientRunnerImportAndStateOnlyWriteback(t *testing.T) {
	ctx := t.Context()
	store := adapterStore(t)
	b := adapterBinding(t, store, statusConfig())
	current := stateID
	writes := 0
	archived := false
	version := "2026-01-02T00:00:00Z"
	issue := func() map[string]any {
		i := wireIssue()
		i["state"] = map[string]any{"id": current}
		i["updatedAt"] = version
		if archived {
			i["archivedAt"] = version
			i["completedAt"] = version
		}
		return i
	}
	statusAPI := statusTransport(t, func(_ *http.Request, v map[string]any) (*http.Response, error) {
		writes++
		require.Len(t, v["input"].(map[string]any), 1)
		current = v["input"].(map[string]any)["stateId"].(string)
		version = fmt.Sprintf("2026-01-%02dT00:00:00Z", 2+writes)
		return dataResponse(map[string]any{"issueUpdate": map[string]any{"success": true, "issue": map[string]any{"id": issueID}}}), nil
	}, issue)
	client := mockClient(t, func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		if bytes.Contains(raw, []byte("KataLinearIssues")) {
			return dataResponse(map[string]any{"team": map[string]any{"issues": map[string]any{"nodes": []any{issue()}, "pageInfo": map[string]any{"hasNextPage": false}}}}), nil
		}
		return statusAPI(r)
	})
	_, err := NewRunner(RunnerConfig{Store: store, Fetcher: client}).RunOnce(ctx, b.ID)
	require.NoError(t, err)
	local := mappedIssue(t, store, b, issueID)
	require.Equal(t, "[Linear EX-1] Example task", local.Title)
	_, _, _, err = store.CloseIssueWithEvents(ctx, local.ID, "done", "worker", "Completed mapped task", nil)
	require.NoError(t, err)
	_, err = NewRunner(RunnerConfig{Store: store, Fetcher: client}).RunOnce(ctx, b.ID)
	require.NoError(t, err)
	require.Equal(t, closedStateID, current)
	require.Equal(t, 1, writes)
	require.Zero(t, pendingCount(t, store, b))
	_, err = NewRunner(RunnerConfig{Store: store, Fetcher: client}).RunOnce(ctx, b.ID)
	require.NoError(t, err)
	require.Equal(t, 1, writes)
	_, _, _, err = store.ReopenIssue(ctx, local.ID, "worker")
	require.NoError(t, err)
	_, err = NewRunner(RunnerConfig{Store: store, Fetcher: client}).RunOnce(ctx, b.ID)
	require.NoError(t, err)
	require.Equal(t, stateID, current)
	require.Equal(t, 2, writes)
	require.Zero(t, pendingCount(t, store, b))

	runner := NewRunner(RunnerConfig{Store: store, Fetcher: client})
	archived, current, version = true, closedStateID, "2026-01-05T00:00:00Z"
	_, err = runner.RunOnce(ctx, b.ID)
	require.NoError(t, err)
	require.Equal(t, "closed", mappedIssue(t, store, b, issueID).Status)

	_, _, _, err = store.ReopenIssue(ctx, local.ID, "worker")
	require.NoError(t, err)
	result, err := runner.RunOnce(ctx, b.ID)
	require.ErrorContains(t, err, "status change for "+local.ShortID+" not sent: linked Linear issue is archived; unarchive it in Linear to sync")
	require.Contains(t, result.Status.LastError, local.ShortID)
	require.Equal(t, 1, pendingCount(t, store, b))

	_, _, _, err = store.CloseIssueWithEvents(ctx, local.ID, "done", "worker", "Completed mapped task", nil)
	require.NoError(t, err)
	_, err = runner.RunOnce(ctx, b.ID)
	require.NoError(t, err)
	require.Zero(t, pendingCount(t, store, b))
	require.Equal(t, 2, writes)
}

func TestClientRunnerImportsIssueComments(t *testing.T) {
	ctx := t.Context()
	store := adapterStore(t)
	b := adapterBinding(t, store, testConfig())
	const commenterID = "66666666-6666-4666-8666-666666666666"
	statusAPI := statusTransport(t, nil, wireIssue)
	client := mockClient(t, func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		switch {
		case bytes.Contains(raw, []byte("KataLinearIssues")):
			return dataResponse(map[string]any{"team": map[string]any{"issues": map[string]any{"nodes": []any{wireIssue()}, "pageInfo": map[string]any{"hasNextPage": false}}}}), nil
		case bytes.Contains(raw, []byte("KataLinearComments")):
			_, v := requestBody(t, r)
			require.Equal(t, map[string]any{"issue": map[string]any{"id": map[string]any{"in": []any{issueID}}}}, v["filter"],
				"comments are read only for the imported issues")
			return dataResponse(map[string]any{"comments": map[string]any{"nodes": []any{
				map[string]any{"id": "77777777-7777-4777-8777-777777777777", "body": "Confirmed the renewal date.", "createdAt": "2026-01-03T04:05:06.789Z", "user": map[string]any{"id": commenterID}, "issue": map[string]any{"id": issueID}},
				map[string]any{"id": "88888888-8888-4888-8888-888888888888", "body": "Posted by an integration.", "createdAt": "2026-01-04T00:00:00Z", "user": nil, "issue": map[string]any{"id": issueID}},
			}, "pageInfo": map[string]any{"hasNextPage": false}}}), nil
		}
		return statusAPI(r)
	})
	for range 2 {
		_, err := NewRunner(RunnerConfig{Store: store, Fetcher: client}).RunOnce(ctx, b.ID)
		require.NoError(t, err)
	}
	comments, err := store.CommentsByIssue(ctx, mappedIssue(t, store, b, issueID).ID)
	require.NoError(t, err)
	require.Len(t, comments, 2, "a repeated run updates the same comments")
	require.Equal(t, "linear:"+commenterID, comments[0].Author)
	require.Equal(t, "Confirmed the renewal date.", comments[0].Body)
	require.Equal(t, time.Date(2026, 1, 3, 4, 5, 6, 789_000_000, time.UTC), comments[0].CreatedAt.UTC())
	require.Equal(t, "linear-unknown", comments[1].Author)
	require.Equal(t, "Posted by an integration.", comments[1].Body)
}

// Two-way binary observations preserve closure metadata; newer one-way content owns it.
func TestRunnerClosureMetadataFollowsMode(t *testing.T) {
	for _, mode := range []string{"one-way", "two-way"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			store := adapterStore(t)
			c := testConfig()
			c.StatusSync = mode
			b := adapterBinding(t, store, c)
			source := newSource()
			source.states = append(source.states, State{ID: projectID, Type: "canceled"})
			source.items[0].StateID = closedStateID
			_, err := NewRunner(RunnerConfig{Store: store, Fetcher: source}).RunOnce(ctx, b.ID)
			require.NoError(t, err)
			before := mappedIssue(t, store, b, issueID)
			require.Equal(t, new("done"), before.ClosedReason)
			source.items[0].StateID = projectID
			source.items[0].UpdatedAt = source.items[0].UpdatedAt.Add(time.Minute)
			_, err = NewRunner(RunnerConfig{Store: store, Fetcher: source}).RunOnce(ctx, b.ID)
			require.NoError(t, err)
			after := mappedIssue(t, store, b, issueID)
			if mode == "two-way" {
				require.Equal(t, before.ClosedReason, after.ClosedReason)
				require.Equal(t, before.ClosedAt, after.ClosedAt)
			} else {
				require.Equal(t, new("wontfix"), after.ClosedReason)
				require.Equal(t, new(source.items[0].UpdatedAt), after.ClosedAt)
			}
			require.Zero(t, pendingCount(t, store, b))
		})
	}
}

// Two-way sweeps reuse the previous content read, so each mapped issue does not
// cost its own request against the shared Linear quota.
func TestStatusSweepReusesPreviousContentRead(t *testing.T) {
	ctx := t.Context()
	store := adapterStore(t)
	b := adapterBinding(t, store, statusConfig())
	source := newSource()
	runner := NewRunner(RunnerConfig{Store: store, Fetcher: source})
	_, err := runner.RunOnce(ctx, b.ID)
	require.NoError(t, err)
	source.items[0].StateID = closedStateID
	source.items[0].UpdatedAt = source.items[0].UpdatedAt.Add(time.Minute)
	for range 2 {
		_, err = runner.RunOnce(ctx, b.ID)
		require.NoError(t, err)
	}
	require.Equal(t, "closed", mappedIssue(t, store, b, issueID).Status)
	require.Zero(t, source.statusReads)
	// Each content observation serves one sweep; without a newer content read
	// the sweep reads Linear directly.
	source.contentErr = fmt.Errorf("content unavailable")
	_, err = runner.RunOnce(ctx, b.ID)
	require.Error(t, err)
	require.Zero(t, source.statusReads)
	_, err = runner.RunOnce(ctx, b.ID)
	require.Error(t, err)
	require.Equal(t, 1, source.statusReads)
}

func batchWireIssues(total int) ([]map[string]any, map[string]map[string]any) {
	issues := make([]map[string]any, total)
	byID := make(map[string]map[string]any, total)
	for n := range total {
		i := wireIssue()
		id := fmt.Sprintf("%08x-1111-4111-8111-111111111111", n+1)
		i["id"] = id
		i["identifier"] = fmt.Sprintf("EX-%d", n+1)
		i["title"] = fmt.Sprintf("Example task %d", n+1)
		issues[n] = i
		byID[id] = i
	}
	return issues, byID
}

func teamIssuesResponse(issues []map[string]any) *http.Response {
	nodes := make([]any, len(issues))
	for n, i := range issues {
		nodes[n] = i
	}
	return dataResponse(map[string]any{"team": map[string]any{"issues": map[string]any{"nodes": nodes, "pageInfo": map[string]any{"hasNextPage": false}}}})
}

func TestClientRunnerOnceBatchesStatusSweep(t *testing.T) {
	ctx := t.Context()
	store := adapterStore(t)
	b := adapterBinding(t, store, statusConfig())

	issues, byID := batchWireIssues(60)

	batchReads := 0
	singleReads := 0
	statusAPI := statusTransport(t, nil, wireIssue)
	client := mockClient(t, func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		switch {
		case bytes.Contains(raw, []byte("KataLinearIssues")):
			return teamIssuesResponse(issues), nil
		case bytes.Contains(raw, []byte("KataLinearBatchStatus")):
			_, v := requestBody(t, r)
			batchReads++
			filter := v["filter"].(map[string]any)["id"].(map[string]any)["in"].([]any)
			nodes := make([]any, 0, len(filter))
			for _, rawID := range filter {
				if item, ok := byID[rawID.(string)]; ok {
					nodes = append(nodes, item)
				}
			}
			return dataResponse(map[string]any{"issues": map[string]any{"nodes": nodes, "pageInfo": map[string]any{"hasNextPage": false}}}), nil
		case bytes.Contains(raw, []byte("KataLinearStatus")):
			_, v := requestBody(t, r)
			singleReads++
			return dataResponse(map[string]any{"issue": byID[v["id"].(string)]}), nil
		}
		return statusAPI(r)
	})

	_, err := NewRunner(RunnerConfig{Store: store, Fetcher: client}).RunOnce(ctx, b.ID)
	require.NoError(t, err)

	closedID := issues[0]["id"].(string)
	issues[0]["state"] = map[string]any{"id": closedStateID}
	issues[0]["updatedAt"] = "2026-01-03T00:00:00Z"
	issues[0]["completedAt"] = "2026-01-03T00:00:00Z"

	batchReads = 0
	singleReads = 0
	_, err = NewRunner(RunnerConfig{Store: store, Fetcher: client}).RunOnce(ctx, b.ID)
	require.NoError(t, err)
	require.Equal(t, 1, batchReads)
	require.Zero(t, singleReads)
	require.Equal(t, "closed", mappedIssue(t, store, b, closedID).Status)
}

func TestClientRunnerStatusBatchFailureStopsPassAndKeepsCursor(t *testing.T) {
	for _, tc := range []struct {
		name         string
		code         int
		retryAfter   string
		rateLimited  bool
		wantAttempts int
		keepCursor   bool
	}{
		{name: "rate limited 429", code: 429, retryAfter: "60", rateLimited: true, wantAttempts: 4, keepCursor: true},
		{name: "temporary 5xx", code: 503, wantAttempts: 4, keepCursor: true},
		{name: "bad request 400", code: 400, wantAttempts: 1, keepCursor: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store := adapterStore(t)
			b := adapterBinding(t, store, statusConfig())

			issues, _ := batchWireIssues(3)

			failBatch := false
			statusAttempts := 0
			singleReads := 0
			statusAPI := statusTransport(t, nil, wireIssue)
			client := mockClient(t, func(r *http.Request) (*http.Response, error) {
				raw, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				r.Body = io.NopCloser(bytes.NewReader(raw))
				switch {
				case bytes.Contains(raw, []byte("KataLinearIssues")):
					return teamIssuesResponse(issues), nil
				case bytes.Contains(raw, []byte("KataLinearBatchStatus")):
					statusAttempts++
					if failBatch {
						res := response(tc.code, `{}`)
						if tc.retryAfter != "" {
							res.Header.Set("Retry-After", tc.retryAfter)
						}
						return res, nil
					}
				case bytes.Contains(raw, []byte("KataLinearStatus")):
					statusAttempts++
					singleReads++
				}
				return statusAPI(r)
			})

			_, err := NewRunner(RunnerConfig{Store: store, Fetcher: client}).RunOnce(ctx, b.ID)
			require.NoError(t, err)

			m0, err := store.ImportMappingBySource(ctx, b.ProjectID, b.SourceKey, "issue", "issue:"+issues[0]["id"].(string))
			require.NoError(t, err)
			m2, err := store.ImportMappingBySource(ctx, b.ProjectID, b.SourceKey, "issue", "issue:"+issues[2]["id"].(string))
			require.NoError(t, err)
			b, err = store.IssueSyncBindingByID(ctx, b.ID)
			require.NoError(t, err)
			initialCursor := db.IssueStatusScanCursor{After: m0.ID, Through: m2.ID}
			rawCfg, err := db.SetIssueStatusScanConfig(b.Config, db.IssueStatusScanState{Sweep: initialCursor})
			require.NoError(t, err)
			_, err = store.ExecContext(ctx, `UPDATE issue_sync_bindings SET config_json = $1 WHERE id = $2`, string(rawCfg), b.ID)
			require.NoError(t, err)

			failBatch = true
			statusAttempts = 0
			singleReads = 0
			_, err = NewRunner(RunnerConfig{Store: store, Fetcher: client}).RunOnce(ctx, b.ID)
			var classified *issuesync.StatusError
			require.ErrorAs(t, err, &classified)
			require.Equal(t, tc.code, classified.HTTPStatus)
			require.Equal(t, tc.rateLimited, classified.RateLimited)
			if tc.keepCursor {
				require.Greater(t, classified.RetryAfter, time.Duration(0))
			} else {
				require.Zero(t, classified.RetryAfter)
			}
			require.Equal(t, tc.wantAttempts, statusAttempts)
			require.Zero(t, singleReads)

			b, err = store.IssueSyncBindingByID(ctx, b.ID)
			require.NoError(t, err)
			scan, err := db.DecodeIssueStatusScan(b.Config)
			require.NoError(t, err)
			if tc.keepCursor {
				require.Equal(t, initialCursor, scan.Sweep)
			} else {
				require.Equal(t, db.IssueStatusScanCursor{}, scan.Sweep)
			}
		})
	}
}

func TestClientRunnerStatusBatchFailureAppliesCachedObservations(t *testing.T) {
	ctx := t.Context()
	store := adapterStore(t)
	b := adapterBinding(t, store, statusConfig())

	issues, _ := batchWireIssues(3)

	contentCount := len(issues)
	failBatch := false
	batchAttempts := 0
	singleReads := 0
	statusAPI := statusTransport(t, nil, wireIssue)
	client := mockClient(t, func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		switch {
		case bytes.Contains(raw, []byte("KataLinearIssues")):
			return teamIssuesResponse(issues[:contentCount]), nil
		case bytes.Contains(raw, []byte("KataLinearBatchStatus")):
			batchAttempts++
			if failBatch {
				return response(503, `{}`), nil
			}
		case bytes.Contains(raw, []byte("KataLinearStatus")):
			singleReads++
		}
		return statusAPI(r)
	})

	runner := NewRunner(RunnerConfig{Store: store, Fetcher: client})
	_, err := runner.RunOnce(ctx, b.ID)
	require.NoError(t, err)

	closedID := issues[0]["id"].(string)
	issues[0]["state"] = map[string]any{"id": closedStateID}
	issues[0]["updatedAt"] = "2026-01-03T00:00:00Z"
	issues[0]["completedAt"] = "2026-01-03T00:00:00Z"
	contentCount = 2

	_, err = runner.RunOnce(ctx, b.ID)
	require.NoError(t, err)
	require.Equal(t, "open", mappedIssue(t, store, b, closedID).Status)

	failBatch = true
	batchAttempts = 0
	singleReads = 0
	_, err = runner.RunOnce(ctx, b.ID)
	var classified *issuesync.StatusError
	require.ErrorAs(t, err, &classified)
	require.Equal(t, 503, classified.HTTPStatus)
	require.Equal(t, 4, batchAttempts)
	require.Zero(t, singleReads)
	require.Equal(t, "closed", mappedIssue(t, store, b, closedID).Status)
}

func TestClientRunnerStatusBatchFailurePreservesUnreachedCachedObservations(t *testing.T) {
	ctx := t.Context()
	store := adapterStore(t)
	b := adapterBinding(t, store, statusConfig())

	issues, byID := batchWireIssues(3)

	contentStart := 0
	failContent := false
	failBatch := false
	batchAttempts := 0
	singleReads := 0
	var requestedIDs []string
	statusAPI := statusTransport(t, nil, wireIssue)
	client := mockClient(t, func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		switch {
		case bytes.Contains(raw, []byte("KataLinearIssues")):
			if failContent {
				return response(500, `{}`), nil
			}
			return teamIssuesResponse(issues[contentStart:]), nil
		case bytes.Contains(raw, []byte("KataLinearBatchStatus")):
			batchAttempts++
			if failBatch {
				res := response(429, `{}`)
				res.Header.Set("Retry-After", "60")
				return res, nil
			}
			_, v := requestBody(t, r)
			filter := v["filter"].(map[string]any)["id"].(map[string]any)["in"].([]any)
			nodes := make([]any, 0, len(filter))
			for _, rawID := range filter {
				id := rawID.(string)
				requestedIDs = append(requestedIDs, id)
				if item, ok := byID[id]; ok {
					nodes = append(nodes, item)
				}
			}
			return dataResponse(map[string]any{"issues": map[string]any{"nodes": nodes, "pageInfo": map[string]any{"hasNextPage": false}}}), nil
		case bytes.Contains(raw, []byte("KataLinearStatus")):
			singleReads++
		}
		return statusAPI(r)
	})

	runner := NewRunner(RunnerConfig{Store: store, Fetcher: client})
	_, err := runner.RunOnce(ctx, b.ID)
	require.NoError(t, err)

	// Omit issues[0] from content so the uncached mapping precedes the cached
	// closed observation for issues[1] on the next sweep page.
	uncachedID := issues[0]["id"].(string)
	closedID := issues[1]["id"].(string)
	issues[1]["state"] = map[string]any{"id": closedStateID}
	issues[1]["updatedAt"] = "2026-01-03T00:00:00Z"
	issues[1]["completedAt"] = "2026-01-03T00:00:00Z"
	contentStart = 1

	_, err = runner.RunOnce(ctx, b.ID)
	require.NoError(t, err)
	require.Equal(t, "open", mappedIssue(t, store, b, closedID).Status)

	// Fail both the batch read and content refresh so issues[0] stops the sweep
	// before issues[1] is reached and no new content read can refill observed.
	failBatch = true
	failContent = true
	batchAttempts = 0
	singleReads = 0
	_, err = runner.RunOnce(ctx, b.ID)
	var classified *issuesync.StatusError
	require.ErrorAs(t, err, &classified)
	require.Equal(t, 429, classified.HTTPStatus)
	require.Equal(t, 4, batchAttempts)
	require.Zero(t, singleReads)
	require.Equal(t, "open", mappedIssue(t, store, b, closedID).Status)

	// Once batch status recovers, the preserved cached observation for issues[1]
	// is applied without requesting issues[1] from Linear.
	failBatch = false
	failContent = false
	requestedIDs = nil
	singleReads = 0
	_, err = runner.RunOnce(ctx, b.ID)
	require.NoError(t, err)
	require.Equal(t, []string{uncachedID}, requestedIDs)
	require.Zero(t, singleReads)
	require.Equal(t, "closed", mappedIssue(t, store, b, closedID).Status)
}
