package db

// CronJobControlRead keeps a job and its effective project metadata cutoff in
// the same backend snapshot without changing the portable definition record.
type CronJobControlRead struct {
	Job      CronJob
	Passover *CronPassoverState
	// LastRun is the job's latest run by creation time, then UID; nil when
	// the job never ran.
	LastRun *CronRunView
}
