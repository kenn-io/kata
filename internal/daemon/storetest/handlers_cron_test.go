package storetest

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
)

// Read the actual delivery projection before committing a child move; the
// buffered response must recheck every issue that supplied delivery evidence.
type deliveryAfterReadStore struct {
	db.Storage
	afterRead func() error
}

func (s *deliveryAfterReadStore) RecurringCronDelivery(ctx context.Context, query db.CronDeliveryQuery, now time.Time) ([]db.CronDeliveryJob, error) {
	out, err := s.Storage.RecurringCronDelivery(ctx, query, now)
	if err == nil && s.afterRead != nil {
		after := s.afterRead
		s.afterRead = nil
		err = after()
	}
	return out, err
}

func TestCronDeliveryResponseRelease(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := daemontest.NewProjectAccessFixture(t, store)
		now := time.Now().UTC().Add(5 * time.Hour)
		clock := func() time.Time { return now }
		f = projectAccessFixtureWithStorage(t, f, store, clock)
		hidden := projectAccessHiddenProject(t, store, "hidden-project")
		j, _, err := store.PutCronJob(t.Context(), db.PutCronJob{ProjectID: f.Private.ID, Name: "Recurring work", Actor: "member", Definition: cron.JobDefinition{Version: 1, Kind: "job", Enabled: true, Trigger: cron.Trigger{Kind: "interval", IntervalSeconds: 7200}, Action: cron.Action{Kind: "notify", Recipient: "current-owner-or-author"}, Issue: &cron.IssuePolicy{Kind: "per-run", ParentUID: f.Issue.UID, Title: "Recurring work"}, Overlap: "allow", Catchup: "latest"}})
		require.NoError(t, err)
		_, err = store.DispatchRecurringCron(t.Context(), db.DispatchRecurringCronIn{ProjectID: f.Private.ID, JobUID: j.UID, ExpectedEventUID: j.DefinitionEventUID, Now: now})
		require.NoError(t, err)
		children, err := store.ChildrenOfIssue(t.Context(), f.Issue.ID)
		require.NoError(t, err)
		require.Len(t, children, 1)
		child := children[0]
		path := fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s?include=delivery", f.Private.ID, j.UID)
		status, _, raw := f.Request(t, http.MethodGet, path, "member", nil, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var response struct {
			Job struct {
				Delivery struct {
					LastChild struct {
						UID string `json:"uid"`
					} `json:"last_child"`
				} `json:"delivery"`
			} `json:"job"`
		}
		require.NoError(t, json.Unmarshal(raw, &response))
		require.Equal(t, child.UID, response.Job.Delivery.LastChild.UID)
		moved := false
		wrapped := &deliveryAfterReadStore{Storage: store, afterRead: func() error {
			_, err := store.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: child.ID, FromProjectID: f.Private.ID, ToProjectID: hidden.ID, IfMatchRev: child.Revision, Actor: "member"})
			moved = err == nil
			return err
		}}
		f = projectAccessFixtureWithStorage(t, f, wrapped, clock)
		status, _, raw = f.Request(t, http.MethodGet, path, "member", nil, nil)
		require.True(t, moved)
		require.Equal(t, http.StatusNotFound, status, string(raw))
		require.NotContains(t, string(raw), child.UID)

		// Once the child lives in an unauthorized project, show and list
		// still succeed and simply omit the hidden child from delivery.
		for _, url := range []string{
			path,
			fmt.Sprintf("/api/v1/projects/%d/cron/jobs?include=delivery", f.Private.ID),
		} {
			status, _, raw = f.Request(t, http.MethodGet, url, "member", nil, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			require.NotContains(t, string(raw), child.UID)
		}
	})
}
