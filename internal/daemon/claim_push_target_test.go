package daemon

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

type claimPendingEvents struct {
	db.Storage
	events []db.Event
}

func (s claimPendingEvents) InstanceUID() string { return "synthetic-instance" }

func (s claimPendingEvents) PendingFederationPushEvents(_ context.Context, _ int64, _ string, after int64, _ int) ([]db.Event, error) {
	var pending []db.Event
	for _, event := range s.events {
		if event.ID > after {
			pending = append(pending, event)
		}
	}
	return pending, nil
}

func TestPendingPushTargetIncludesLaterMoveOrSnapshot(t *testing.T) {
	uid := "synthetic-issue"
	other := "other-issue"
	for _, types := range [][2]string{{"issue.created", "issue.moved"}, {"issue.created", "issue.snapshot"}, {"issue.moved", "issue.created"}, {"issue.snapshot", "issue.created"}} {
		t.Run(types[0]+"-then-"+types[1], func(t *testing.T) {
			store := claimPendingEvents{events: []db.Event{
				{ID: 1, Type: types[0], IssueUID: &uid},
				{ID: 2, Type: "issue.created", IssueUID: &other},
				{ID: 3, Type: types[1], IssueUID: &uid},
			}}
			id, err := pendingPushMaterializingEventID(t.Context(), store, db.FederationBinding{}, uid)
			require.NoError(t, err)
			require.EqualValues(t, 3, id)
		})
	}
}
