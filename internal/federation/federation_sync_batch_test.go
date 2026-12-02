package federation

import (
	"encoding/json/v2"
	"slices"
	"strconv"
	"strings"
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

func TestFederationPushIngestBatchGrowth(t *testing.T) {
	measure := func(n int) testing.BenchmarkResult {
		events := make([]db.Event, n)
		for i := range events {
			events[i] = db.Event{ID: int64(i + 1), Type: "issue.created", Payload: `{}`}
		}
		result := testing.Benchmark(func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				_, _, _, err := nextFederationPushIngestBatch(events)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
		return result
	}
	var timingRatios []float64
	for i := range 3 {
		var small, large testing.BenchmarkResult
		if i%2 == 0 {
			small, large = measure(250), measure(1000)
		} else {
			large, small = measure(1000), measure(250)
		}
		if large.AllocedBytesPerOp() >= 6*small.AllocedBytesPerOp() {
			t.Errorf("250 events: %d bytes; 1000 events: %d bytes", small.AllocedBytesPerOp(), large.AllocedBytesPerOp())
		}
		timingRatios = append(timingRatios, float64(large.NsPerOp())/float64(small.NsPerOp()))
	}
	slices.Sort(timingRatios)
	require.Less(t, timingRatios[1], 5.0, "1000-to-250 event timing ratios: %v", timingRatios)
}

func BenchmarkFederationPushIngestBatch(b *testing.B) {
	for _, n := range []int{250, 500, 1000} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			events := make([]db.Event, n)
			for i := range events {
				events[i] = db.Event{ID: int64(i + 1), Type: "issue.created", Payload: `{}`}
			}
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

func TestFederationPushIngestBatchRejectsSingleOversizedBaseline(t *testing.T) {
	event := db.Event{ID: 1, Type: "issue.snapshot", Payload: `{"text":"` + strings.Repeat("x", maxFederationHubIngestBodyBytes) + `"}`}
	_, _, _, err := nextFederationPushIngestBatch([]db.Event{event})
	require.ErrorIs(t, err, ErrFederationAdoptionBaselineTooLarge)
}
