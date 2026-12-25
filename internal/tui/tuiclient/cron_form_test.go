package tuiclient

import (
	"encoding/json/jsontext"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
)

const (
	cronTestParent = "01ARZ3NDEKTSV4RRFFQ69G5FAW"
	cronTestIssue  = "01ARZ3NDEKTSV4RRFFQ69G5FAX"
)

func nativeRecord() db.CronJob {
	return db.CronJob{
		UID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Name: "Weekly report", DefinitionEventUID: "01ARZ3NDEKTSV4RRFFQ69G5FB2",
		Definition: cron.JobDefinition{
			Version: 1, Kind: "job", Enabled: true,
			Trigger: cron.Trigger{Kind: "cron", Cron: "0 9 * * 1", Timezone: "UTC"},
			Action:  cron.Action{Kind: "notify", Recipient: "current-owner-or-author"},
			Issue:   &cron.IssuePolicy{Kind: "per-run", ParentUID: cronTestParent, Title: "Report"},
			Overlap: "allow", Catchup: "latest",
		},
	}
}

func executeRecord(options string) db.CronJob {
	return db.CronJob{
		UID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Name: "Digest", DefinitionEventUID: "01ARZ3NDEKTSV4RRFFQ69G5FB2",
		Definition: manualExecuteJob(options),
	}
}

func manualExecuteJob(options string) cron.JobDefinition {
	return cron.JobDefinition{
		Version: 1, Kind: "job", Enabled: true,
		Trigger: cron.Trigger{Kind: "manual"},
		Action:  cron.Action{Kind: "execute", Prompt: "Line one\nLine two"},
		Issue:   &cron.IssuePolicy{Kind: "per-run", Title: "Digest", ScheduledOffsetSeconds: new(int64(3600))},
		Overlap: "forbid", Catchup: "latest",
		Options: jsontext.Value(options),
	}
}
