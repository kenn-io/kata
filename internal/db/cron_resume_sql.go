package db

// ResumeCronJobIn retains the selected job revision across a discard retry.
type ResumeCronJobIn struct {
	ProjectID                    int64
	UID, ExpectedEventUID, Actor string
	DiscardMissed                bool
	// Access carries the caller's cron grants into the write transaction.
	Access CronAccessCheck
}

// ResumeCronJobOut retains the job and exact committed events.
type ResumeCronJobOut struct {
	Job    CronJob
	Events []Event
}
