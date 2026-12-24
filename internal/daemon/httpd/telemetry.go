package httpd

import (
	"context"
)

// TelemetryReporter admits and captures UI telemetry events; the daemon's
// telemetry.Reporter satisfies it.
type TelemetryReporter interface {
	EventAllowed(event string) bool
	Enabled() bool
	SanitizeProperties(event string, properties map[string]any) (map[string]any, error)
	Capture(event string, properties map[string]any) error
}

// CaptureCoreAction reports a core action to telemetry, except for issue-
// scoped callers.
func CaptureCoreAction(ctx context.Context, cfg Config, event, surface string) {
	if cfg.Telemetry == nil || IssueScopeFromContext(ctx) != nil || surface == "" {
		return
	}
	_ = cfg.Telemetry.Capture(event, map[string]any{"surface": surface})
}
