package crondb

import (
	"context"

	"go.kenn.io/kata/internal/db"
)

// CronDefinitions is the dormant shared configuration storage API.
type CronDefinitions interface {
	PutCronJob(context.Context, db.PutCronJob) (db.CronJob, []db.Event, error)
	PutCronWorkflow(context.Context, db.PutCronWorkflow) (db.CronWorkflow, db.Event, error)
	CronJob(context.Context, int64, string) (db.CronJob, error)
	CronWorkflow(context.Context, int64, string) (db.CronWorkflow, error)
	CronWorkflowMetadata(context.Context, int64, string) (db.CronDefinition, error)
	ListCronJobs(context.Context, db.CronList) ([]db.CronJob, error)
	ListCronWorkflows(context.Context, db.CronList) ([]db.CronWorkflow, error)
	ListCronWorkflowCatalog(context.Context, db.CronList) (db.CronWorkflowCatalog, error)
}
