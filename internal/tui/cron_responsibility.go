package tui

import (
	"fmt"
	"strings"

	"go.kenn.io/kata/internal/authorname"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/pkg/client/generated"
)

// cronDefinitionResponsibility reads preferences straight from the decoded
// options. ok is false for a definition version this build does not know.
func cronDefinitionResponsibility(version int64, options map[string]any, native bool) (cron.Responsibility, bool) {
	return cron.DefinitionResponsibility(version, options["adapter"], options["executor"], native)
}

func cronJobResponsibility(j generated.CronJob) (cron.Responsibility, bool) {
	def := cron.JobDefinition{Action: cron.Action{Kind: j.Definition.Action.Kind}}
	if j.Definition.Issue != nil {
		def.Issue = &cron.IssuePolicy{Kind: j.Definition.Issue.Kind}
	}
	return cronDefinitionResponsibility(j.Definition.Version, j.Definition.Options, cron.IsRecurringIssueJob(def))
}

func cronWorkflowResponsibility(w generated.CronWorkflow) (cron.Responsibility, bool) {
	return cronDefinitionResponsibility(w.Definition.Version, w.Definition.Options, false)
}

func cronPreferenceSearch(r cron.Responsibility) string {
	return strings.Join([]string{deref(r.Adapter), deref(r.Executor)}, " ")
}

// cronResponsibilityFields keeps creator provenance, execution assignment and
// configured preferences apart. Observed runs appear only in run history.
func cronResponsibilityFields(d *cronDoc, author string, version int64, r cron.Responsibility, ok bool) {
	d.field("Author", authorname.Display(author)+" (creator)")
	switch {
	case !ok:
		d.field("Runtime", fmt.Sprintf("not classified (definition version %d)", version))
		return
	case r.RuntimeStatus == "daemon":
		d.field("Runtime", "owning daemon (health unknown)")
	default:
		d.field("Actor", "unknown")
		d.field("Runtime", "unknown; Kata has no runtime registration, so the next runner is not known")
	}
	if r.Adapter != nil {
		d.field("Adapter preference", *r.Adapter)
	}
	if r.Executor != nil {
		d.field("Executor preference", *r.Executor)
	}
}

// cronExecutor is a run's self-reported executor label.
func cronExecutor(r generated.CronRun) string {
	if label := cron.RunResponsibility(r.Actor, r.ExecutorLabel).Runtime; label != nil {
		return *label
	}
	return "unreported"
}

func cronRunAttribution(r generated.CronRun) string {
	return "actor " + authorname.Display(r.Actor) + " · executor " + cronExecutor(r)
}
