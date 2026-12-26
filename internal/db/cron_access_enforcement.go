package db

import (
	"strings"
)

// CronPermissionError names the missing grant for clients while preserving the
// stable ErrCronPermissionDenied classification.
type CronPermissionError struct{ Grant string }

func (e *CronPermissionError) Error() string { return "cron permission denied: " + e.Grant }
func (e *CronPermissionError) Unwrap() error { return ErrCronPermissionDenied }

// CronMergeAccessPolicyError names the cron grants a merge would broaden.
type CronMergeAccessPolicyError struct {
	Grants []string
}

func (e *CronMergeAccessPolicyError) Error() string {
	return ErrProjectMergeAccessPolicy.Error() + ": cron " + strings.Join(e.Grants, " and ") + " grant"
}

func (e *CronMergeAccessPolicyError) Unwrap() error { return ErrProjectMergeAccessPolicy }
