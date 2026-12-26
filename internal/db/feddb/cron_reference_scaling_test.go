package feddb

import (
	"context"
	"database/sql/driver"

	"modernc.org/sqlite"
)

// The observer delegates SQL to real SQLite and counts consumed rows, rather
// than guessing cost from query text or measuring scheduler-sensitive time.
type referenceWork struct {
	queries, rows, bodyBytes int
	capture                  func(string, []driver.NamedValue)
}
type referenceConnector struct{ work *referenceWork }

func (c referenceConnector) Driver() driver.Driver { return &sqlite.Driver{} }
func (c referenceConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.Driver().Open(":memory:")
	if err != nil {
		return nil, err
	}
	return &referenceConnection{Conn: conn, work: c.work}, nil
}

type referenceConnection struct {
	driver.Conn
	work *referenceWork
}

func (c *referenceConnection) QueryContext(ctx context.Context, q string, a []driver.NamedValue) (driver.Rows, error) {
	c.work.queries++
	if c.work.capture != nil {
		c.work.capture(q, a)
	}
	r, err := c.Conn.(driver.QueryerContext).QueryContext(ctx, q, a)
	if err != nil {
		return nil, err
	}
	return &referenceRows{Rows: r, work: c.work}, nil
}
func (c *referenceConnection) ExecContext(ctx context.Context, q string, a []driver.NamedValue) (driver.Result, error) {
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, a)
}

type referenceRows struct {
	driver.Rows
	work *referenceWork
}

func (r *referenceRows) Next(v []driver.Value) error {
	err := r.Rows.Next(v)
	if err == nil {
		r.work.rows++
		for index, column := range r.Columns() {
			if column == "body" {
				switch body := v[index].(type) {
				case string:
					r.work.bodyBytes += len(body)
				case []byte:
					r.work.bodyBytes += len(body)
				}
			}
		}
	}
	return err
}
