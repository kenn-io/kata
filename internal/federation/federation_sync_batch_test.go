package federation

import (
	"encoding/json/v2"
	"strconv"
	"strings"
	"testing"
	"time"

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

func BenchmarkFederationPushIngestBatch(b *testing.B) {
	for _, n := range []int{250, 1000} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			events := make([]db.Event, n)
			for i := range events {
				issueUID := "01HZNQ7VFPK1XGD8R5MABCD4EY"
				payload := `{"uid":"` + issueUID + `","short_id":"` + shortIDForSyncTest(issueUID) + `","title":"example","body":"","author":"agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`
				events[i] = db.Event{ID: int64(i + 1), UID: issueUID, OriginInstanceUID: issueUID, ProjectID: 1, ProjectUID: issueUID, ProjectName: "spoke-project", IssueUID: &issueUID, Type: "issue.created", Actor: "agent", Payload: payload, HLCPhysicalMS: int64(i + 1), ContentHash: strings.Repeat("a", 64), CreatedAt: time.Date(2026, 5, 23, 12, 0, i+1, 0, time.UTC)}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_, _, _, err := nextFederationPushIngestBatch(events)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestFederationPushIngestBatchSizeBoundaries(t *testing.T) {
	for _, baseline := range []bool{false, true} {
		name, eventType := "ordinary", "issue.created"
		if baseline {
			name, eventType = "baseline", "issue.snapshot"
		}
		t.Run(name, func(t *testing.T) {
			for _, extra := range []int{0, 1} {
				events := []db.Event{
					{ID: 1, Type: eventType, Actor: "a\"b", ProjectName: "a\\b", Payload: `{"text":"\\escaped"}`},
					{ID: 2, Type: eventType, Payload: `{"text":""}`},
				}
				stage, end := "", int64(0)
				if baseline {
					stage, end = api.FederationAdoptionBaselineComplete, 2
				}
				body, err := json.Marshal(api.FederationIngestEventsRequestBody{SchemaVersion: db.CurrentSchemaVersion(), AdoptionBaseline: stage, AdoptionBaselineEndEventID: end, Events: federationIngestEnvelopes(events)})
				require.NoError(t, err)
				events[1].Payload = `{"text":"` + strings.Repeat("x", maxFederationPushIngestBodyBytes-len(body)+extra) + `"}`
				batch, _, _, err := nextFederationPushIngestBatch(events)
				require.NoError(t, err)
				require.Len(t, batch, 2-extra)
			}
			large := db.Event{ID: 1, Type: eventType, Payload: `{"text":"` + strings.Repeat("x", maxFederationPushIngestBodyBytes) + `"}`}
			batch, _, _, err := nextFederationPushIngestBatch([]db.Event{large})
			require.NoError(t, err)
			require.Len(t, batch, 1)
		})
	}
}
