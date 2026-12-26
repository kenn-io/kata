package tui

import "go.kenn.io/kata/pkg/client/generated"

// cronProjectObservations preserves the project's loaded link order and uses
// recorded workflow identities only. Current definitions cannot supply a
// missing ID. A job detail reads its own pages instead; see cronJobRuns.
func cronProjectObservations(runs []generated.CronRun, ref cronRef) []generated.CronRun {
	var matching []generated.CronRun
	if ref.uid == "" || ref.kind != cronWorkflows {
		return matching
	}
	for _, r := range runs {
		if uid := r.WorkflowUID; uid != nil && *uid == ref.uid {
			matching = append(matching, r)
		}
	}
	return matching
}
