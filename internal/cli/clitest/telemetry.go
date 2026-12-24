package clitest

import (
	"context"
	"maps"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"

	"go.kenn.io/kit/telemetry/posthog"

	"go.kenn.io/kata/internal/telemetry"
)

// CLIUseTelemetry is the daemon's reporter.
type CLIUseTelemetry struct {
	FakeTelemetryReporter
	Mu       sync.Mutex
	captured []map[string]any
	Events   []string
}

// EventAllowed accepts the events that CLI use reports send.
func (*CLIUseTelemetry) EventAllowed(event string) bool {
	return event == "error_shown" || event == "search_empty" || event == "app_opened" || event == "agent_active" || event == "agent_call_count"
}

// Enabled reports true.
func (*CLIUseTelemetry) Enabled() bool { return true }

// SanitizeProperties rejects every event.
func (*CLIUseTelemetry) SanitizeProperties(string, map[string]any) (map[string]any, error) {
	return nil, telemetry.ErrUnsupportedEvent
}

// Capture records an event and its properties.
func (c *CLIUseTelemetry) Capture(event string, properties map[string]any) error {
	c.Mu.Lock()
	defer c.Mu.Unlock()
	c.captured = append(c.captured, properties)
	c.Events = append(c.Events, event)
	return nil
}

// Recorded returns the properties of every recorded event.
func (c *CLIUseTelemetry) Recorded() []map[string]any {
	c.Mu.Lock()
	defer c.Mu.Unlock()
	return append([]map[string]any(nil), c.captured...)
}

// SettledCLIUse waits for command-owned report workers before assertions. Inside
// the bubble a report's deadline runs on the bubble's clock, which stays still
// while the request is on the network, so a loaded machine cannot expire the
// short hook deadline before the daemon receives the event.
func SettledCLIUse(t *testing.T, run func(*testing.T)) {
	t.Helper()
	saved := http.DefaultTransport
	transport := saved.(*http.Transport).Clone()
	transport.DisableKeepAlives = true // Idle real-network readers would keep the synctest bubble alive.
	http.DefaultTransport = transport
	defer func() { http.DefaultTransport = saved }()
	synctest.Test(t, func(t *testing.T) {
		run(t)
		synctest.Wait()
	})
}

// FakeTelemetryReporter is a telemetry client that records events and can run
// a callback for each.
type FakeTelemetryReporter struct {
	Mu          sync.Mutex
	Events      []FakeTelemetryEvent
	OnCapture   func(string)
	OnConfirmed func(context.Context, posthog.Delivery) (posthog.Status, error)
}

// FakeTelemetryEvent is an event that FakeTelemetryReporter recorded.
type FakeTelemetryEvent struct {
	Event      string
	Properties map[string]any
	Delivery   posthog.Delivery
}

// Enabled reports true.
func (f *FakeTelemetryReporter) Enabled() bool { return true }

// EventAllowed reports false, so that CLI use reports send nothing.
func (f *FakeTelemetryReporter) EventAllowed(string) bool { return false }

// SanitizeProperties rejects every event.
func (*FakeTelemetryReporter) SanitizeProperties(string, map[string]any) (map[string]any, error) {
	return nil, telemetry.ErrUnsupportedEvent
}

// Capture records an event.
func (f *FakeTelemetryReporter) Capture(event string, properties map[string]any) error {
	f.Mu.Lock()
	f.Events = append(f.Events, FakeTelemetryEvent{Event: event, Properties: properties})
	onCapture := f.OnCapture
	f.Mu.Unlock()
	if onCapture != nil {
		onCapture(event)
	}
	return nil
}

// CaptureConfirmed records an event and returns its delivery status.
func (f *FakeTelemetryReporter) CaptureConfirmed(ctx context.Context, event string, properties map[string]any, delivery posthog.Delivery) (posthog.Status, error) {
	f.Mu.Lock()
	f.Events = append(f.Events, FakeTelemetryEvent{Event: event, Properties: properties, Delivery: delivery})
	f.Mu.Unlock()
	if f.OnConfirmed != nil {
		return f.OnConfirmed(ctx, delivery)
	}
	return posthog.StatusDelivered, nil
}

// Close does nothing.
func (f *FakeTelemetryReporter) Close() error { return nil }

// EventCount returns the number of recorded events.
func (f *FakeTelemetryReporter) EventCount() int {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	return len(f.Events)
}

// EventAt returns a copy of a recorded event.
func (f *FakeTelemetryReporter) EventAt(i int) FakeTelemetryEvent {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	event := f.Events[i]
	props := make(map[string]any, len(event.Properties))
	maps.Copy(props, event.Properties)
	event.Properties = props
	return event
}
