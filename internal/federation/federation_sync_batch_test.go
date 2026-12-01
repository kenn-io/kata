package federation

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

func TestFederationPushIngestBatchEndsOrdinaryBatchAtTarget(t *testing.T) {
	event := func(id int64, typ string) db.Event {
		return db.Event{ID: id, UID: typ + strconv.FormatInt(id, 10), Type: typ, Payload: "{}"}
	}
	ids := func(events []db.Event) []int64 {
		var out []int64
		for _, e := range events {
			out = append(out, e.ID)
		}
		return out
	}
	cases := []struct {
		name         string
		segment      []db.Event
		through      int64
		want         []int64
		wantBaseline string
		wantEnd      int64
	}{
		{"ordinary stops at target", []db.Event{event(1, "issue.created"), event(2, "issue.created"), event(3, "issue.moved")}, 2, []int64{1, 2}, "", 0},
		{"unbounded keeps all", []db.Event{event(1, "issue.created"), event(2, "issue.created")}, 0, []int64{1, 2}, "", 0},
		{"baseline keeps its whole segment and end marker", []db.Event{event(1, "issue.snapshot"), event(2, "issue.snapshot"), event(3, "issue.snapshot")}, 1, []int64{1, 2, 3}, api.FederationAdoptionBaselineComplete, 3},
		{"snapshots before an ordinary event stay ordinary", []db.Event{event(1, "issue.snapshot"), event(2, "issue.snapshot"), event(3, "issue.created")}, 2, []int64{1, 2}, "", 0},
		{"target already behind the segment leaves nothing", []db.Event{event(5, "issue.created")}, 2, nil, "", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			batch, baseline, end, err := federationPushIngestBatch(c.segment, c.segment, c.through)
			require.NoError(t, err)
			require.Equal(t, c.want, ids(batch))
			require.Equal(t, c.wantBaseline, baseline)
			require.Equal(t, c.wantEnd, end)
		})
	}
}
