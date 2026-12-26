package db

import (
	"context"
	"errors"
)

// ErrCronSummaryAdmissionRequired requests an upstream check after rollback.
var ErrCronSummaryAdmissionRequired = errors.New("structured cron summary admission required")

// ErrCronSessionsAdmissionRequired requests an upstream check for session
// references after rollback.
var ErrCronSessionsAdmissionRequired = errors.New("cron run sessions admission required")

// CronRunAdmissionRequiredError identifies which retained run features require
// upstream hub confirmation before committing on a spoke.
type CronRunAdmissionRequiredError struct {
	Sessions  bool
	SummaryV2 bool
}

func (e *CronRunAdmissionRequiredError) Error() string {
	if e.Sessions {
		return ErrCronSessionsAdmissionRequired.Error()
	}
	return ErrCronSummaryAdmissionRequired.Error()
}

func (e *CronRunAdmissionRequiredError) Unwrap() []error {
	var errs []error
	if e.Sessions {
		errs = append(errs, ErrCronSessionsAdmissionRequired)
	}
	if e.SummaryV2 {
		errs = append(errs, ErrCronSummaryAdmissionRequired)
	}
	return errs
}

// CronSummaryBindingKey is the context key of WithCronSummaryBinding.
type CronSummaryBindingKey struct{}

// CronSummaryBinding is the value that WithCronSummaryBinding stores.
type CronSummaryBinding struct{ Expected *FederationBinding }

// CronSessionsBindingKey is the context key of WithCronSessionsBinding.
type CronSessionsBindingKey struct{}

// CronSessionsBinding is the value that WithCronSessionsBinding stores.
type CronSessionsBinding struct{ Expected *FederationBinding }

// WithCronSummaryBinding fences the exact endpoint whose support was checked.
// A nil binding also fences standalone admission against a concurrent join.
func WithCronSummaryBinding(ctx context.Context, expected *FederationBinding) context.Context {
	return context.WithValue(ctx, CronSummaryBindingKey{}, CronSummaryBinding{expected})
}

// WithCronSessionsBinding fences the exact endpoint whose session support was
// checked. A nil binding also fences standalone admission against a concurrent join.
func WithCronSessionsBinding(ctx context.Context, expected *FederationBinding) context.Context {
	return context.WithValue(ctx, CronSessionsBindingKey{}, CronSessionsBinding{expected})
}
