package db

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// CronQuery is supplied by the backend's pinned export snapshot.
type CronQuery func(context.Context, string, ...any) (*sql.Rows, error)

// CronTime scans a stored timestamp from either store into Target.
type CronTime struct{ Target *time.Time }

// Scan accepts the timestamp forms of both stores.
func (s CronTime) Scan(value any) error {
	if v, ok := value.(time.Time); ok {
		*s.Target = v.UTC()
		return nil
	}
	var raw string
	switch v := value.(type) {
	case string:
		raw = v
	case []byte:
		raw = string(v)
	default:
		return fmt.Errorf("invalid cron timestamp type %T", value)
	}
	v, err := time.Parse(time.RFC3339Nano, raw)
	if err == nil {
		*s.Target = v
	}
	return err
}
