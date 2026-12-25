package linearsync

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

const closedStateID = "66666666-6666-4666-8666-666666666666"

func TestStatusWriteRefreshesLiveTargetsAfterCachedRead(t *testing.T) {
	changed := false
	current := stateID
	var writes []string
	c := mockClient(t, func(r *http.Request) (*http.Response, error) {
		query, variables := requestBody(t, r)
		switch {
		case strings.Contains(query, "KataLinearScope"):
			return dataResponse(map[string]any{"viewer": map[string]any{"organization": map[string]any{"id": workspaceID}}, "team": map[string]any{"id": teamID, "name": "Example team", "organization": map[string]any{"id": workspaceID}, "archivedAt": nil}}), nil
		case strings.Contains(query, "KataLinearStates"):
			closedType := "completed"
			if changed {
				closedType = "canceled"
			}
			nodes := []any{map[string]any{"id": stateID, "type": "unstarted", "position": 0, "team": map[string]any{"id": teamID}, "archivedAt": nil}, map[string]any{"id": closedStateID, "type": closedType, "position": 1, "team": map[string]any{"id": teamID}, "archivedAt": nil}}
			if changed {
				nodes = append(nodes, map[string]any{"id": projectID, "type": "completed", "position": 2, "team": map[string]any{"id": teamID}, "archivedAt": nil})
			}
			return dataResponse(map[string]any{"workflowStates": map[string]any{"nodes": nodes, "pageInfo": map[string]any{"hasNextPage": false}}}), nil
		case strings.Contains(query, "KataLinearStatus"):
			i := wireIssue()
			i["state"] = map[string]any{"id": current}
			return dataResponse(map[string]any{"issue": i}), nil
		case strings.Contains(query, "KataLinearUpdate"):
			current = variables["input"].(map[string]any)["stateId"].(string)
			writes = append(writes, current)
			return dataResponse(map[string]any{"issueUpdate": map[string]any{"success": true, "issue": map[string]any{"id": issueID}}}), nil
		default:
			t.Fatalf("unexpected query %s", query)
			return nil, nil
		}
	})
	session, err := c.ForRun(t.Context(), statusConfig())
	require.NoError(t, err)
	run := &linearStatusRun{session: session, status: session.(StatusSession), config: statusConfig()}
	mapping := db.IssueStatusMapping{Mapping: db.ImportMapping{ExternalID: "issue:" + issueID}}
	_, err = run.ReadStatus(t.Context(), mapping)
	require.NoError(t, err)
	changed = true
	_, err = run.WriteStatus(t.Context(), mapping, "closed", func() error { return nil })
	require.NoError(t, err)
	require.Equal(t, []string{projectID}, writes, "a cached completed state that became canceled must not receive a completion write")
}

func statusConfig() Config { c := testConfig(); c.StatusSync = "two-way"; return c }

func TestStatusRefusesTrashedIssue(t *testing.T) {
	for _, operation := range []string{"read", "write"} {
		t.Run(operation, func(t *testing.T) {
			writes := 0
			c := mockClient(t, statusTransport(t, func(*http.Request, map[string]any) (*http.Response, error) {
				writes++
				return dataResponse(map[string]any{"issueUpdate": map[string]any{"success": true, "issue": map[string]any{"id": issueID}}}), nil
			}, func() map[string]any { i := wireIssue(); i["trashed"] = true; return i }))
			s, err := c.ForRun(t.Context(), statusConfig())
			require.NoError(t, err)
			status := s.(StatusSession)
			if operation == "read" {
				_, err = status.ReadStatus(t.Context(), statusConfig(), issueID)
			} else {
				_, err = status.WriteStatus(t.Context(), statusConfig(), issueID, "closed", func() error { return nil })
			}
			var classified *issuesync.StatusError
			require.ErrorAs(t, err, &classified)
			require.True(t, classified.Blocked)
			require.Zero(t, writes)
		})
	}
}

func TestStatusReadbackTrashRetainsAmbiguity(t *testing.T) {
	mutated := false
	c := mockClient(t, statusTransport(t, func(*http.Request, map[string]any) (*http.Response, error) {
		mutated = true
		return dataResponse(map[string]any{"issueUpdate": map[string]any{"success": true, "issue": map[string]any{"id": issueID}}}), nil
	}, func() map[string]any {
		i := wireIssue()
		if mutated {
			i["state"] = map[string]any{"id": closedStateID}
			i["trashed"] = true
		}
		return i
	}))
	s, err := c.ForRun(t.Context(), statusConfig())
	require.NoError(t, err)
	_, err = s.(StatusSession).WriteStatus(t.Context(), statusConfig(), issueID, "closed", func() error { return nil })
	var classified *issuesync.StatusError
	require.ErrorAs(t, err, &classified)
	require.True(t, classified.Ambiguous)
}

func statusTransport(t *testing.T, mutation func(*http.Request, map[string]any) (*http.Response, error), issue func() map[string]any) roundTrip {
	return func(r *http.Request) (*http.Response, error) {
		query, v := requestBody(t, r)
		switch {
		case strings.Contains(query, "KataLinearScope"):
			return dataResponse(map[string]any{"viewer": map[string]any{"organization": map[string]any{"id": workspaceID}}, "team": map[string]any{"id": teamID, "name": "Example team", "organization": map[string]any{"id": workspaceID}, "archivedAt": nil}}), nil
		case strings.Contains(query, "KataLinearStates"):
			return dataResponse(map[string]any{"workflowStates": map[string]any{"nodes": []any{map[string]any{"id": stateID, "type": "unstarted", "position": 0, "team": map[string]any{"id": teamID}, "archivedAt": nil}, map[string]any{"id": closedStateID, "type": "completed", "position": 1, "team": map[string]any{"id": teamID}, "archivedAt": nil}}, "pageInfo": map[string]any{"hasNextPage": false}}}), nil
		case strings.Contains(query, "KataLinearBatchStatus"):
			return dataResponse(map[string]any{"issues": map[string]any{"nodes": []any{issue()}, "pageInfo": map[string]any{"hasNextPage": false}}}), nil
		case strings.Contains(query, "KataLinearStatus"):
			require.Equal(t, issueID, v["id"])
			return dataResponse(map[string]any{"issue": issue()}), nil
		case strings.Contains(query, "KataLinearUpdate"):
			return mutation(r, v)
		case strings.Contains(query, "KataLinearComments"):
			return dataResponse(map[string]any{"comments": map[string]any{"nodes": []any{}, "pageInfo": map[string]any{"hasNextPage": false}}}), nil
		default:
			t.Fatalf("unexpected query %s", query)
			return nil, nil
		}
	}
}
func TestStatusWritesOnlyStateAndVerifiesReadback(t *testing.T) {
	current := stateID
	writes := 0
	admissions := 0
	c := mockClient(t, statusTransport(t, func(_ *http.Request, v map[string]any) (*http.Response, error) {
		writes++
		require.Equal(t, map[string]any{"id": issueID, "input": map[string]any{"stateId": closedStateID}}, v)
		current = closedStateID
		return dataResponse(map[string]any{"issueUpdate": map[string]any{"success": true, "issue": map[string]any{"id": issueID}}}), nil
	}, func() map[string]any { i := wireIssue(); i["state"] = map[string]any{"id": current}; return i }))
	s, err := c.ForRun(t.Context(), statusConfig())
	require.NoError(t, err)
	status := s.(StatusSession)
	got, err := status.WriteStatus(t.Context(), statusConfig(), issueID, "closed", func() error { admissions++; return nil })
	require.NoError(t, err)
	require.Equal(t, "closed", got.Status)
	require.Equal(t, closedStateID, *got.RawStatus)
	require.Equal(t, "done", got.ClosedReason)
	_, err = status.WriteStatus(t.Context(), statusConfig(), issueID, "closed", func() error { admissions++; return nil })
	require.NoError(t, err)
	require.Equal(t, 1, writes)
	require.Equal(t, 1, admissions)
	_, err = status.WriteStatus(t.Context(), testConfig(), issueID, "open", func() error { return nil })
	require.Error(t, err)
	require.Equal(t, 1, writes)
}
func TestStatusMutationUnprovenOutcomesAreAmbiguous(t *testing.T) {
	for _, body := range []string{`{"data":{"issueUpdate":{"success":true,"issue":{"id":"` + issueID + `"}}},"errors":[{"message":"secret body"}]}`, `{"data":{"issueUpdate":{"success":false}}}`, `{"data":{}}`, `{"data":{"issueUpdate":{"success":true,"issue":{"id":"` + teamID + `"}}}}`} {
		calls := 0
		c := mockClient(t, statusTransport(t, func(*http.Request, map[string]any) (*http.Response, error) { calls++; return response(200, body), nil }, wireIssue))
		s, err := c.ForRun(t.Context(), statusConfig())
		require.NoError(t, err)
		_, err = s.(StatusSession).WriteStatus(t.Context(), statusConfig(), issueID, "closed", func() error { return nil })
		var classified *issuesync.StatusError
		require.ErrorAs(t, err, &classified)
		require.True(t, classified.Ambiguous)
		require.Equal(t, 1, calls)
		require.NotContains(t, err.Error(), "secret body")
	}
}
func TestStatusWriteRejectionKeepsAuthAndRateLimitCauses(t *testing.T) {
	for _, tc := range []struct {
		code          string
		auth, limited bool
	}{{"FORBIDDEN", true, false}, {"RATELIMITED", false, true}} {
		c := mockClient(t, statusTransport(t, func(*http.Request, map[string]any) (*http.Response, error) {
			return response(200, `{"errors":[{"extensions":{"code":"`+tc.code+`"}}]}`), nil
		}, wireIssue))
		s, err := c.ForRun(t.Context(), statusConfig())
		require.NoError(t, err)
		_, err = s.(StatusSession).WriteStatus(t.Context(), statusConfig(), issueID, "closed", func() error { return nil })
		var classified *issuesync.StatusError
		require.ErrorAs(t, err, &classified)
		require.Equal(t, tc.auth, classified.AuthFailure, tc.code)
		require.Equal(t, tc.limited, classified.RateLimited, tc.code)
	}
}
func TestStatusScopeArchiveAndAdmissionGuards(t *testing.T) {
	for _, change := range []func(map[string]any){func(i map[string]any) { i["team"] = map[string]any{"id": projectID} }, func(i map[string]any) { i["archivedAt"] = "2026-01-03T00:00:00Z" }, func(i map[string]any) { i["updatedAt"] = nil }} {
		writes := 0
		c := mockClient(t, statusTransport(t, func(*http.Request, map[string]any) (*http.Response, error) { writes++; return nil, nil }, func() map[string]any { i := wireIssue(); change(i); return i }))
		s, err := c.ForRun(t.Context(), statusConfig())
		require.NoError(t, err)
		_, err = s.(StatusSession).WriteStatus(t.Context(), statusConfig(), issueID, "closed", func() error { return nil })
		require.Error(t, err)
		require.Zero(t, writes)
	}
	writes := 0
	c := mockClient(t, statusTransport(t, func(*http.Request, map[string]any) (*http.Response, error) { writes++; return nil, nil }, wireIssue))
	s, err := c.ForRun(t.Context(), statusConfig())
	require.NoError(t, err)
	_, err = s.(StatusSession).WriteStatus(t.Context(), statusConfig(), issueID, "closed", func() error { return context.Canceled })
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, writes)
}
func TestStatusReadbackScopeChangeRetainsAmbiguity(t *testing.T) {
	mutated := false
	c := mockClient(t, statusTransport(t, func(*http.Request, map[string]any) (*http.Response, error) {
		mutated = true
		return dataResponse(map[string]any{"issueUpdate": map[string]any{"success": true, "issue": map[string]any{"id": issueID}}}), nil
	}, func() map[string]any {
		i := wireIssue()
		if mutated {
			i["team"] = map[string]any{"id": projectID}
		}
		return i
	}))
	s, err := c.ForRun(t.Context(), statusConfig())
	require.NoError(t, err)
	_, err = s.(StatusSession).WriteStatus(t.Context(), statusConfig(), issueID, "closed", func() error { return nil })
	var classified *issuesync.StatusError
	require.ErrorAs(t, err, &classified)
	require.True(t, classified.Ambiguous)
}
func TestStatusTargetsRequireLiveSelectedTypes(t *testing.T) {
	c := statusConfig()
	states := []State{{ID: stateID, Type: "unstarted", Position: 2}, {ID: closedStateID, Type: "completed", Position: 3}}
	require.NoError(t, ValidateStatusTargets(c, states))
	c.OpenStateID = closedStateID
	require.Error(t, ValidateStatusTargets(c, states))
	c.OpenStateID = projectID
	require.Error(t, ValidateStatusTargets(c, states))
	require.Error(t, ValidateStatusTargets(statusConfig(), states[:1]))
	// Source versions and closure times remain provider-owned timestamps.
	i := testIssue()
	at := i.UpdatedAt.Add(-time.Minute)
	i.CompletedAt = &at
	status, reason, closed, err := issueStatus(i, "completed")
	require.NoError(t, err)
	require.Equal(t, "closed", status)
	require.Equal(t, "done", *reason)
	require.Equal(t, at, *closed)
	// A closure stamped just after the last update (issue created directly as Done) is clamped.
	late := i.UpdatedAt.Add(52 * time.Millisecond)
	i.CompletedAt = &late
	status, _, closed, err = issueStatus(i, "completed")
	require.NoError(t, err)
	require.Equal(t, "closed", status)
	require.Equal(t, i.UpdatedAt.UTC().Truncate(time.Millisecond), *closed)
}

// The verification read after a write reuses the workflow just loaded instead
// of spending more quota on scope and state reads.
func TestStatusWriteLoadsWorkflowOnce(t *testing.T) {
	current := stateID
	workflowReads := 0
	transport := statusTransport(t, func(*http.Request, map[string]any) (*http.Response, error) {
		current = closedStateID
		return dataResponse(map[string]any{"issueUpdate": map[string]any{"success": true, "issue": map[string]any{"id": issueID}}}), nil
	}, func() map[string]any { i := wireIssue(); i["state"] = map[string]any{"id": current}; return i })
	c := mockClient(t, func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		if strings.Contains(string(raw), "KataLinearScope") || strings.Contains(string(raw), "KataLinearStates") {
			workflowReads++
		}
		r.Body = io.NopCloser(strings.NewReader(string(raw)))
		return transport(r)
	})
	s, err := c.ForRun(t.Context(), statusConfig())
	require.NoError(t, err)
	got, err := s.(StatusSession).WriteStatus(t.Context(), statusConfig(), issueID, "closed", func() error { return nil })
	require.NoError(t, err)
	require.Equal(t, "closed", got.Status)
	require.Equal(t, 2, workflowReads, "one scope read and one workflow read per write")
}

func TestStatusPrefetchHandlesArchivedAndTrashedFallback(t *testing.T) {
	const trashedID = "77777777-7777-4777-8777-777777777777"
	batchReads := 0
	var singleReads []string
	archivedIssue := func() map[string]any {
		i := wireIssue()
		i["state"] = map[string]any{"id": closedStateID}
		i["archivedAt"] = "2026-01-03T00:00:00Z"
		i["completedAt"] = "2026-01-03T00:00:00Z"
		i["updatedAt"] = "2026-01-03T00:00:00Z"
		return i
	}
	trashedIssue := func() map[string]any {
		i := wireIssue()
		i["id"] = trashedID
		i["trashed"] = true
		return i
	}
	c := mockClient(t, func(r *http.Request) (*http.Response, error) {
		query, v := requestBody(t, r)
		switch {
		case strings.Contains(query, "KataLinearScope"):
			return dataResponse(map[string]any{"viewer": map[string]any{"organization": map[string]any{"id": workspaceID}}, "team": map[string]any{"id": teamID, "name": "Example team", "organization": map[string]any{"id": workspaceID}, "archivedAt": nil}}), nil
		case strings.Contains(query, "KataLinearStates"):
			return dataResponse(map[string]any{"workflowStates": map[string]any{"nodes": []any{map[string]any{"id": stateID, "type": "unstarted", "position": 0, "team": map[string]any{"id": teamID}, "archivedAt": nil}, map[string]any{"id": closedStateID, "type": "completed", "position": 1, "team": map[string]any{"id": teamID}, "archivedAt": nil}}, "pageInfo": map[string]any{"hasNextPage": false}}}), nil
		case strings.Contains(query, "KataLinearBatchStatus"):
			batchReads++
			require.Contains(t, query, "includeArchived: true")
			return dataResponse(map[string]any{"issues": map[string]any{"nodes": []any{archivedIssue()}, "pageInfo": map[string]any{"hasNextPage": false}}}), nil
		case strings.Contains(query, "KataLinearStatus"):
			id := v["id"].(string)
			singleReads = append(singleReads, id)
			require.Equal(t, trashedID, id)
			return dataResponse(map[string]any{"issue": trashedIssue()}), nil
		default:
			t.Fatalf("unexpected query %s", query)
			return nil, nil
		}
	})
	session, err := c.ForRun(t.Context(), statusConfig())
	require.NoError(t, err)
	run := &linearStatusRun{session: session, status: session.(StatusSession), config: statusConfig()}
	archivedMapping := db.IssueStatusMapping{Mapping: db.ImportMapping{ExternalID: "issue:" + issueID}}
	trashedMapping := db.IssueStatusMapping{Mapping: db.ImportMapping{ExternalID: "issue:" + trashedID}}

	run.PrefetchStatuses(t.Context(), []db.IssueStatusMapping{archivedMapping, trashedMapping})

	got, err := run.ReadStatus(t.Context(), archivedMapping)
	require.NoError(t, err)
	require.True(t, got.Archived)
	require.Equal(t, "closed", got.Status)

	_, err = run.ReadStatus(t.Context(), trashedMapping)
	var classified *issuesync.StatusError
	require.ErrorAs(t, err, &classified)
	require.True(t, classified.Blocked)
	require.Equal(t, 1, batchReads)
	require.Equal(t, []string{trashedID}, singleReads)
}

func TestStatusPrefetchFallsBackOnBatchError(t *testing.T) {
	const secondID = "77777777-7777-4777-8777-777777777777"
	batchReads := 0
	var singleReads []string
	c := mockClient(t, func(r *http.Request) (*http.Response, error) {
		query, v := requestBody(t, r)
		switch {
		case strings.Contains(query, "KataLinearScope"):
			return dataResponse(map[string]any{"viewer": map[string]any{"organization": map[string]any{"id": workspaceID}}, "team": map[string]any{"id": teamID, "name": "Example team", "organization": map[string]any{"id": workspaceID}, "archivedAt": nil}}), nil
		case strings.Contains(query, "KataLinearStates"):
			return dataResponse(map[string]any{"workflowStates": map[string]any{"nodes": []any{map[string]any{"id": stateID, "type": "unstarted", "position": 0, "team": map[string]any{"id": teamID}, "archivedAt": nil}, map[string]any{"id": closedStateID, "type": "completed", "position": 1, "team": map[string]any{"id": teamID}, "archivedAt": nil}}, "pageInfo": map[string]any{"hasNextPage": false}}}), nil
		case strings.Contains(query, "KataLinearBatchStatus"):
			batchReads++
			return response(200, `{"errors":[{"message":"batch query failed"}]}`), nil
		case strings.Contains(query, "KataLinearStatus"):
			id := v["id"].(string)
			singleReads = append(singleReads, id)
			i := wireIssue()
			i["id"] = id
			if id == secondID {
				i["state"] = map[string]any{"id": closedStateID}
				i["completedAt"] = "2026-01-02T00:00:00Z"
			}
			return dataResponse(map[string]any{"issue": i}), nil
		default:
			t.Fatalf("unexpected query %s", query)
			return nil, nil
		}
	})
	session, err := c.ForRun(t.Context(), statusConfig())
	require.NoError(t, err)
	run := &linearStatusRun{session: session, status: session.(StatusSession), config: statusConfig()}
	first := db.IssueStatusMapping{Mapping: db.ImportMapping{ExternalID: "issue:" + issueID}}
	second := db.IssueStatusMapping{Mapping: db.ImportMapping{ExternalID: "issue:" + secondID}}

	run.PrefetchStatuses(t.Context(), []db.IssueStatusMapping{first, second})

	gotFirst, err := run.ReadStatus(t.Context(), first)
	require.NoError(t, err)
	require.Equal(t, "open", gotFirst.Status)

	gotSecond, err := run.ReadStatus(t.Context(), second)
	require.NoError(t, err)
	require.Equal(t, "closed", gotSecond.Status)

	require.Equal(t, 1, batchReads)
	require.Equal(t, []string{issueID, secondID}, singleReads)
}
