package crondb

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"time"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

func encodeCronRequest(request db.CronRequest) (jsontext.Value, error) {
	return json.Marshal(db.CronRequestValue{Kind: request.Kind, JobUID: request.JobUID, DefinitionEventUID: request.DefinitionEventUID, RunUID: request.RunUID, RequestedBy: request.RequestedBy, RequestedAt: request.RequestedAt, ExpiresAt: request.ExpiresAt})
}

func validateCronRequestFreshness(id string, now time.Time) error {
	requested := uid.MustTime(id)
	if requested.Year() > 9999 || requested.After(now.Add(5*time.Second)) {
		return fmt.Errorf("%w: request UID is ahead of the daemon clock; check clocks and submit a fresh UID", cron.ErrInvalid)
	}
	if requested.Before(now.Add(-30 * time.Second)) {
		return fmt.Errorf("%w: use a fresh request UID after checking clocks", db.ErrCronRequestExpired)
	}
	return nil
}

func cronRequestReadState(answered bool, expiresAt, now time.Time) string {
	if answered {
		return "answered"
	}
	if !now.Before(expiresAt) {
		return "expired"
	}
	return "pending"
}
