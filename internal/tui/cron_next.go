package tui

import (
	"encoding/json/v2"
	"time"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/pkg/client/generated"
)

const cronNextCount = 3

// cronNativeParent returns the parent issue UID of a native recurring job and
// "" for every other job.
func cronNativeParent(j generated.CronJob) string {
	def := cron.JobDefinition{Action: cron.Action{Kind: j.Definition.Action.Kind}}
	if j.Definition.Issue != nil {
		def.Issue = &cron.IssuePolicy{Kind: j.Definition.Issue.Kind}
	}
	if !cron.IsRecurringIssueJob(def) {
		return ""
	}
	return deref(j.Definition.Issue.ParentUID)
}

// cronNextRuns previews when a job runs next using the daemon's own schedule
// step. Native jobs deliver on those instants, so they read "Next". Kata does
// not run an adapter's job: its cron and once instants are the adapter's own
// trigger times and its interval has no instant at all.
func cronNextRuns(p cronData, j generated.CronJob, now time.Time) (label string, lines []string) {
	native := cronNativeParent(j) != ""
	label = "Triggers"
	if native {
		label = "Next"
	}
	if kind := j.Definition.Trigger.Kind; !native && kind != "cron" && kind != "once" || native && kind != "cron" && kind != "interval" {
		return "", nil
	}
	raw, err := json.Marshal(j.Definition)
	def, decodeErr := cron.DecodeJob(raw)
	if err != nil || decodeErr != nil {
		return label, []string{"unavailable"}
	}
	passover := p.passovers[j.UID]
	if def.Enabled && passover != nil && passover.Invalid {
		return label, []string{"unavailable"}
	}
	var parent *cron.PreviewParent
	if open, known := p.parentOpen[cronNativeParent(j)]; native && known {
		parent = &cron.PreviewParent{Open: open}
		if progress, ok := p.progress[j.UID]; ok {
			if def.Enabled && open && passover != nil {
				applied, err := cron.ApplyPassover(progress, passover.Through)
				if err != nil {
					return label, []string{"unavailable"}
				}
				progress = applied
			}
			parent.Progress = &progress
		}
	}
	if def.Enabled && !native && passover != nil && passover.Through.After(now) {
		now = passover.Through
	}
	preview, err := cron.PreviewJob(def, parent, now, cronNextCount)
	if err != nil {
		return label, []string{"unavailable"}
	}
	switch preview.Status {
	case "paused":
		return label, []string{"none while paused"}
	case "parent_closed":
		return label, []string{"none while the parent is closed"}
	case "unavailable":
		return label, []string{"unavailable"}
	}
	zone := cron.TriggerLocation(def.Trigger)
	for _, t := range preview.Times {
		layout := "2006-01-02 15:04 MST"
		if def.Trigger.Kind == "interval" && def.Trigger.IntervalSeconds%60 != 0 || t.Second() != 0 {
			layout = "2006-01-02 15:04:05 MST"
		}
		lines = append(lines, t.In(zone).Format(layout))
	}
	if len(lines) == 0 {
		return "", nil
	}
	return label, lines
}

// cronParentEvent reports an event about the parent issue of a loaded native
// job. Its status, deletion, restoration and progress metadata all change what
// the Jobs tab shows, so the cron data reloads.
func (m Model) cronParentEvent(msg eventReceivedMsg) bool {
	if m.cron.data == nil || msg.issueUID == "" {
		return false
	}
	for _, j := range m.cron.data.jobs {
		if parent := cronNativeParent(j); parent != "" && parent == msg.issueUID {
			return true
		}
	}
	return false
}
