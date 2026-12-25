package tuiclient

import (
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
)

func workflowRecord() db.CronWorkflow {
	return db.CronWorkflow{
		UID:                "01ARZ3NDEKTSV4RRFFQ69G5FAW",
		Name:               "Deploy",
		DefinitionEventUID: "01ARZ3NDEKTSV4RRFFQ69G5FB3",
		Definition:         cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "ship", Kind: "prompt", Prompt: "Ship it"}}},
	}
}
