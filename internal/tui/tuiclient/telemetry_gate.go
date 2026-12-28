package tuiclient

import (
	"context"
	"time"

	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// TelemetryGate sends the app_opened and screen_viewed events at most once a day
// for each daemon and screen.
type TelemetryGate struct{ clientpkg.TelemetryGate }

// NewTelemetryGate returns a gate that has sent nothing yet.
func NewTelemetryGate() *TelemetryGate { return new(TelemetryGate) }

type telemetryRequestKey struct{}

// IsTelemetryRequest reports whether ctx belongs to a usage report. The client
// does not retry a failed report.
func IsTelemetryRequest(ctx context.Context) bool { return ctx.Value(telemetryRequestKey{}) == true }

type telemetryClaimKey struct{ target, event, screen string }

func (g *TelemetryGate) report(ctx context.Context, key telemetryClaimKey, send func(context.Context) (*generated.CaptureTelemetryEventResponse, error)) error {
	claim := ""
	if key.event == "app_opened" || key.event == "screen_viewed" {
		claim = clientpkg.TelemetryDayMarkerPathForKey(key.target+"\n"+key.event+"\n"+key.screen, "tui-")
	}
	_, err := g.Report(ctx, key.target, claim, time.Now().UTC().Format(time.DateOnly), false, func(ctx context.Context) (*generated.CaptureTelemetryEventResponse, error) {
		return send(context.WithValue(ctx, telemetryRequestKey{}, true))
	})
	return err
}
