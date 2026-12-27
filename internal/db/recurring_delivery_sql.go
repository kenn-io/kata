package db

import (
	"time"
)

// RecurringDelivery describes durable evidence, evaluated locally without writes.
type RecurringDelivery struct {
	State        string                    `json:"state"`
	Reason       string                    `json:"reason,omitempty"`
	Error        string                    `json:"error,omitempty"`
	Authority    string                    `json:"authority"`
	DeliversHere bool                      `json:"delivers_here"`
	EvaluatedAt  time.Time                 `json:"evaluated_at"`
	Anchor       *time.Time                `json:"anchor,omitempty"`
	Through      *time.Time                `json:"through,omitempty"`
	Scan         *RecurringDeliveryScan    `json:"scan,omitempty"`
	NextDueAt    *time.Time                `json:"next_due_at,omitempty"`
	Pending      *RecurringDeliveryPending `json:"pending,omitempty"`
	LastChild    *RecurringChild           `json:"last_child,omitempty"`
}

// RecurringDeliveryScan exposes the durable scan cursor, without internal fencing.
type RecurringDeliveryScan struct {
	Until  time.Time `json:"until"`
	Cursor time.Time `json:"cursor"`
}

// RecurringDeliveryPending is a bounded hypothetical next sweep.
type RecurringDeliveryPending struct {
	Count  int        `json:"count"`
	More   bool       `json:"more"`
	Oldest *time.Time `json:"oldest,omitempty"`
}

// RecurringChild is visible occurrence evidence. Ordering uses ScheduledAt then UID.
type RecurringChild struct {
	UID         string    `json:"uid"`
	ScheduledAt time.Time `json:"scheduled_at"`
}

// CronDeliveryQuery selects jobs whose delivery status is read together.
type CronDeliveryQuery struct {
	ProjectID      int64
	IncludeDeleted bool
	JobUID         string
}

// CronDeliveryJob pairs a job and its effective cutoff with its delivery status.
type CronDeliveryJob struct {
	CronJobControlRead
	Delivery *RecurringDelivery
}
