package cron

import (
	"testing"
	"time"
	_ "time/tzdata"
)

func TestAdapterScheduleProfile(t *testing.T) {
	anchor := time.Date(2030, 1, 1, 0, 0, 0, 123, time.UTC)
	for _, tc := range []struct {
		name         string
		trigger      Trigger
		cursor, want time.Time
	}{
		{"interval before creation", Trigger{Kind: "interval", IntervalSeconds: 60}, anchor.Add(-time.Hour), anchor.Add(time.Minute)},
		{"fractional grid", Trigger{Kind: "interval", IntervalSeconds: 60}, anchor.Add(time.Minute - time.Nanosecond), anchor.Add(time.Minute)},
		{"distant anchor", Trigger{Kind: "interval", IntervalSeconds: 60}, anchor.AddDate(500, 0, 0), anchor.AddDate(500, 0, 0).Add(time.Minute)},
		{"every effective duration", Trigger{Kind: "cron", Cron: "@every 1500ms"}, anchor, anchor.Add(time.Second)},
		{"once at creation excluded", Trigger{Kind: "once", At: anchor.Format(time.RFC3339Nano)}, anchor.Add(-time.Hour), time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next, err := AdapterSchedule(tc.trigger, anchor)
			if err != nil {
				t.Fatal(err)
			}
			if got := next(tc.cursor); !got.Equal(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
	for _, trigger := range []Trigger{{Kind: "manual"}, {Kind: "cron", Cron: "invalid"}} {
		if _, err := AdapterSchedule(trigger, anchor); err == nil {
			t.Errorf("accepted %+v", trigger)
		}
	}
}
