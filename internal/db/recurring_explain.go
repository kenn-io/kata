package db

import (
	"go.kenn.io/kata/internal/cron"
)

// RecurringExplanation describes live eligibility, never a committed delivery.
// Detail is always a public fixed message.
type RecurringExplanation struct {
	Reason cron.DispatchReason `json:"reason"`
	Detail string              `json:"detail,omitempty"`
}
