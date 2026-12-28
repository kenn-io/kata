package tuiclient

import (
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
)

func pausedNative() db.CronJob {
	job := nativeRecord()
	job.Definition.Enabled = false
	job.Definition.Trigger = cron.Trigger{Kind: "interval", IntervalSeconds: 60}
	job.Definition.Catchup = "all"
	return job
}
