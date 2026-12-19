package db

import (
	"context"
	"time"
)

type uiTimingKey struct{}

// WithUISnapshotTiming attaches a request-local observer for fixed store phases.
func WithUISnapshotTiming(ctx context.Context, observe func(string, time.Duration)) context.Context {
	return context.WithValue(ctx, uiTimingKey{}, observe)
}

// RecordUISnapshotTiming records a fixed phase without recording issue data.
func RecordUISnapshotTiming(ctx context.Context, phase string, started time.Time) {
	if observe, ok := ctx.Value(uiTimingKey{}).(func(string, time.Duration)); ok {
		observe(phase, time.Since(started))
	}
}
