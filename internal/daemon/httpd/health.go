package httpd

import (
	"time"

	"go.kenn.io/kata/internal/db"
)

// ReconcilerHealth is the operator-visible state surfaced in /health.
type ReconcilerHealth struct {
	Configured      bool       `json:"configured"`
	LastSuccessAt   *time.Time `json:"last_success_at,omitempty"`
	LastError       string     `json:"-"`
	FailureCause    string     `json:"-"`
	LastErrorStatus int        `json:"last_error_status,omitempty"`
	Embedded        int64      `json:"embedded"`
	Skipped         int64      `json:"skipped"`
	Backlog         int64      `json:"backlog"`
	RatePerSecond   *float64   `json:"rate_per_second,omitempty"`
	ETASeconds      *int64     `json:"eta_seconds,omitempty"`
	StartedAt       *time.Time `json:"started_at,omitempty"`
	LastProgressAt  *time.Time `json:"last_progress_at,omitempty"`
	// ProducerErrors holds the last failed upstream producer check for each
	// shared project UID. Project federation status reports it under project
	// access; /health does not.
	ProducerErrors map[string]ProducerFailure `json:"-"`
}

// ProducerFailure is a failed producer check and the selection it was
// observed under. A later selection makes the failure obsolete.
type ProducerFailure struct {
	Message  string
	Producer db.ProjectEmbeddingProducer
}
