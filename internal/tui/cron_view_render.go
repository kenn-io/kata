package tui

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/mattn/go-runewidth"
	"go.kenn.io/kata/internal/authorname"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/cronusage"
	"go.kenn.io/kata/pkg/client/generated"
	"go.kenn.io/kit/tui/helplayout"
	"go.kenn.io/kit/tui/termtext"
)

var cronTabNames = [...]string{"kata", "jobs", "runs", "workflows"}

// A nonzero digit past nanoseconds would be lost by time.Parse.
var cronStepSubnanosecond = regexp.MustCompile(`\.[0-9]{9}[0-9]*[1-9][0-9]*(Z|[+-])`)

type cronLineKind uint8

const (
	cronFieldLine cronLineKind = iota
	cronWrapLine
	cronHeadingLine
)

type cronLine struct {
	kind   cronLineKind
	text   string
	target cronRef
}

func cronTabs(tab int) string {
	names := slices.Clone(cronTabNames[:])
	names[tab] = tabActive.Render("[" + names[tab] + "]")
	names[cronKata] += " カタ"
	return strings.Join(names, " ")
}
func cronSchedule(t generated.TriggerResponse) string {
	return formatCronSchedule(t, false)
}

func formatCronSchedule(t generated.TriggerResponse, includeRaw bool) string {
	value := t.Kind
	switch t.Kind {
	case "cron":
		value = deref(t.Cron)
		if label, ok := cronScheduleLabel(value); ok {
			if includeRaw {
				value = label + " · " + value
			} else {
				value = label
			}
		}
	case "interval":
		value = "every " + (time.Duration(deref(t.IntervalSeconds)) * time.Second).String()
	case "once":
		value = "once " + deref(t.At)
		if at, err := time.Parse(time.RFC3339Nano, deref(t.At)); err == nil {
			zone := time.UTC
			if deref(t.Timezone) != "" {
				if loc, err := time.LoadLocation(deref(t.Timezone)); err == nil {
					zone = loc
				}
			}
			value = "once " + at.In(zone).Format("2006-01-02 15:04")
		}
	case "issue-deadline":
		if lead := deref(t.LeadSeconds); lead > 0 {
			value += ", " + cronLead(lead) + " before"
		}
	}
	if zone := deref(t.Timezone); zone != "" && zone != "UTC" {
		value += " (" + zone + ")"
	}
	return value
}

func cronLead(seconds int64) string {
	for _, unit := range []struct {
		seconds int64
		name    string
	}{{86400, "day"}, {3600, "hour"}, {60, "minute"}, {1, "second"}} {
		if seconds%unit.seconds == 0 {
			count := seconds / unit.seconds
			name := unit.name
			if count != 1 {
				name += "s"
			}
			return fmt.Sprintf("%d %s", count, name)
		}
	}
	return ""
}

func cronAction(p cronData, j generated.CronJob) string {
	if j.Definition.Action.Kind == "notify" {
		return "notify"
	}
	if uid := deref(j.Definition.Action.WorkflowUID); uid != "" {
		return "workflow " + cronDefinitionName(p, uid, true)
	}
	return "prompt"
}

// cronRunName is the job a run belongs to, or its workflow when no job ran it.
// The daemon names both at read time, deleted definitions included. An older
// daemon sends no names, so the job list names the job, then the bare UID.
func cronRunName(p cronData, r generated.CronRun) string {
	if name := deref(r.JobName); name != "" {
		return name
	}
	if name := deref(r.WorkflowName); name != "" {
		return "workflow " + name
	}
	return cronDefinitionName(p, deref(r.JobUID), false)
}

// cronRunIssue is the run's issue as #short-id, even after the issue was
// deleted, falling back to its UID.
func cronRunIssue(r generated.CronRun) string {
	if id := deref(r.IssueShortID); id != "" {
		return "#" + id
	}
	return deref(r.IssueUID)
}
func cronTime(t *time.Time) string {
	if t == nil {
		return "—"
	}
	return t.Format("01-02 15:04")
}

// cronLastReal finds the newest loaded outcome, optionally before a skip.
// Runs are read after Jobs and may already include a newer occurrence.
func cronLastReal(runs []generated.CronRun, uid string, workflow bool, before *generated.CronRun) *generated.CronRun {
	for i := range runs {
		r := &runs[i]
		ref := r.JobUID
		if workflow {
			ref = r.WorkflowUID
		}
		if deref(ref) == uid && r.Status != "skipped" && (before == nil || r.CreatedAt.Before(before.CreatedAt) || r.CreatedAt.Equal(before.CreatedAt) && r.UID < before.UID) {
			return r
		}
	}
	return nil
}

func cronLast(runs []generated.CronRun, uid string, workflow bool) string {
	if r := cronLastReal(runs, uid, workflow, nil); r != nil {
		return cronRunStatus(*r) + " " + humanizeRelative(r.CreatedAt)
	}
	return "—"
}

// cronJobLastRun keeps the latest status used for filtering separate from
// the label, which may also show an earlier outcome or a stale marker.
func cronJobLastRun(p *cronData, uid string) (status, label string) {
	if p.lastRuns == nil {
		return "", cronLast(p.runs, uid, false)
	}
	r, ok := p.lastRuns[uid]
	if !ok {
		return string(generated.ListCronJobsQueryStatusNeverRan), "never ran"
	}
	if r.Status != "skipped" {
		return r.Status, cronRunStatus(r) + " " + humanizeRelative(r.CreatedAt)
	}
	if prev := cronLastReal(p.runs, uid, false, &r); prev != nil {
		outcome := cronRunStatus(*prev)
		if outcome == "running · stale" {
			outcome = "run·stale"
		}
		return r.Status, "skipped·" + outcome
	}
	return r.Status, "skipped"
}

func cronRunStatus(r generated.CronRun) string {
	if r.Status == "running" && r.Staleness != nil && r.Staleness.Stale {
		return "running · stale"
	}
	return r.Status
}
func cronCount(n int, noun string) string {
	if n != 1 {
		noun += "s"
	}
	return fmt.Sprintf("%d %s", n, noun)
}

func cronWorkflowUsage(p cronData, uid string) string {
	if p.jobsErr != nil {
		return "unknown"
	}
	return cronCount(len(p.workflowJobs(uid)), "job")
}

// cronColumn is one list column. Width 0 shares the remaining width. A row too
// narrow for every column drops them in increasing drop order; 0 never drops.
// Established fields outrank the author, and run attribution outranks timing.
type cronColumn struct {
	header string
	width  int
	drop   int
}

var cronColumns = [...][]cronColumn{
	nil,
	{{"Job", 0, 0}, {"State", 7, 0}, {"Trigger", 17, 4}, {"Action", 18, 3}, {"Last loaded run", 18, 2}, {"Author", 12, 1}},
	{{"Status", 10, 0}, {"Job", 0, 0}, {"Occurrence", 12, 1}, {"Started", 11, 2}, {"Ended", 11, 3}, {"Actor", 12, 6}, {"Executor", 12, 5}, {"Summary", 0, 4}},
	{{"Workflow", 0, 0}, {"Steps", 5, 4}, {"Used by", 7, 5}, {"Last loaded run", 18, 3}, {"Updated", 11, 2}, {"Author", 12, 1}},
}

// cronMinFlex is the narrowest name or summary worth keeping a column for.
const cronMinFlex = 12

// cronVisibleColumns returns the indexes of the columns that fit width and
// the width of each column.
func cronVisibleColumns(cols []cronColumn, width int) ([]int, []int) {
	keep := make([]int, len(cols))
	for i := range keep {
		keep[i] = i
	}
	for {
		fixed, flex := 2+len(keep)-1, 0
		for _, i := range keep {
			fixed += cols[i].width
			if cols[i].width == 0 {
				flex++
			}
		}
		next := -1
		if flex > 0 && (width-fixed)/flex < cronMinFlex {
			for k, i := range keep {
				if d := cols[i].drop; d > 0 && (next < 0 || d < cols[keep[next]].drop) {
					next = k
				}
			}
		}
		if next < 0 {
			widths := make([]int, len(cols))
			for _, i := range keep {
				widths[i] = cols[i].width
				if widths[i] == 0 {
					widths[i] = max((width-fixed)/max(flex, 1), 1)
				}
			}
			return keep, widths
		}
		keep = slices.Delete(keep, next, next+1)
	}
}

func cronScreen(m Model) (string, string, []cronLine) {
	if len(m.cron.stack) > 0 {
		return cronDetail(m, m.cron.stack[len(m.cron.stack)-1].ref)
	}
	cols := cronColumns[m.cron.tab]
	jobStatus := ""
	if m.cron.tab == cronJobs && m.cron.data != nil {
		cols = slices.Clone(cols)
		if m.cronJobStatusAvailable() {
			jobStatus = m.cron.jobStatus
			cols[4].header = "Last run"
			cols[3].drop, cols[4].drop = 2, 3
		}
		if m.cron.showArchived && slices.ContainsFunc(m.cron.data.jobs, func(j generated.CronJob) bool { return j.DeletedAt != nil }) {
			cols[1].width = 8
		}
	}
	if m.cron.tab == cronRuns && m.cron.data != nil && slices.ContainsFunc(m.cron.data.runs, func(r generated.CronRun) bool {
		return cronRunStatus(r) != r.Status
	}) {
		// Reserve the marker only when shown, preserving summary space otherwise.
		cols = slices.Clone(cols)
		cols[0].width = 15
	}
	visible, widths := cronVisibleColumns(cols, m.width)
	// Wide Jobs rows share the name's surplus with Action (column 3), which
	// keeps its own width when the name is narrower.
	if m.cron.tab == cronJobs && slices.Contains(visible, 3) {
		if surplus := widths[0] - widths[3]; surplus > 0 {
			widths[0] -= surplus / 2
			widths[3] += surplus / 2
		}
	}
	format := func(cells []string) string {
		out := make([]string, 0, len(visible))
		for _, i := range visible {
			out = append(out, padToWidth(truncate(sanitizeForLine(cells[i]), widths[i]), widths[i]))
		}
		return truncate(strings.Join(out, " "), max(m.width-2, 0))
	}
	headers := make([]string, len(cols))
	for i, c := range cols {
		headers[i] = c.header
	}
	lines := []cronLine{}
	// Filtering matches every field, visible at this width or not.
	add := func(uid string, cells []string, extra string) {
		if cronMatches(sanitizeForLine(strings.Join(cells, " ")+" "+extra), m.cron.lists[m.cron.tab].query) {
			lines = append(lines, cronLine{text: format(cells), target: cronRef{m.cron.tab, uid}})
		}
	}
	if p := m.cron.data; p != nil {
		runs := p.runs
		switch m.cron.tab {
		case cronJobs:
			for _, j := range p.jobs {
				if j.DeletedAt != nil && !m.cron.showArchived {
					continue
				}
				status, last := cronJobLastRun(p, j.UID)
				if jobStatus != "" && status != jobStatus {
					continue
				}
				r, _ := cronJobResponsibility(j)
				cells := []string{j.Name, cronJobState(j), cronSchedule(j.Definition.Trigger), cronAction(*p, j), last, authorname.Display(j.Author)}
				add(j.UID, cells, cronPreferenceSearch(r))
			}
		case cronRuns:
			for _, r := range runs {
				add(r.UID, []string{cronRunStatus(r), cronRunName(*p, r), deref(r.OccurrenceKey), cronTime(r.StartedAt), cronTime(r.EndedAt), authorname.Display(r.Actor), cronExecutor(r), cronSummaryPreview(r.Summary)}, deref(r.Teammate))
			}
		case cronWorkflows:
			for _, w := range p.workflows {
				name := w.Name
				if w.DeletedAt != nil {
					if !m.cron.showArchived {
						continue
					}
					name = "(archived) " + name
				}
				r, _ := cronWorkflowResponsibility(w)
				add(w.UID, []string{name, fmt.Sprint(len(w.Definition.Steps)), cronWorkflowUsage(*p, w.UID), cronLast(runs, w.UID, true), cronTime(&w.UpdatedAt), authorname.Display(w.Author)}, cronPreferenceSearch(r))
			}
		}
	}
	noun := []string{"", "job", "run", "workflow"}[m.cron.tab]
	title := cronCount(len(lines), noun)
	if jobStatus != "" {
		title += " · status " + jobStatus
	}
	if m.cron.tab == cronRuns {
		title = cronCount(len(lines), "loaded run") + " · newest 100"
		if m.cron.data != nil && m.cron.data.skippedLeftOut {
			title += " · skipped not loaded"
		}
	}
	return title, format(headers), lines
}

// Lists and documents share a line cursor and viewport. Links retain their
// target on every wrapped line so ordinary movement reaches all content.
type cronDoc struct {
	width      int
	labelWidth int
	lines      []cronLine
}

func (d *cronDoc) text(value string, target cronRef) {
	// Lip Gloss expands tabs to four spaces. Do it before measuring and wrapping.
	value = strings.ReplaceAll(sanitizeForDisplay(value), "\t", "    ")
	value = strings.Join(termtext.Wrap(value, max(d.width, 1)), "\n")
	for line := range strings.SplitSeq(runewidth.Wrap(value, max(d.width, 1)), "\n") {
		d.lines = append(d.lines, cronLine{text: line, target: target})
	}
}
func (d *cronDoc) field(label, value string) {
	if pad := fmt.Sprintf("%-*s ", d.labelWidth, label+":"); value != "" {
		if d.width-len(pad) < 2 { // Wide characters need two cells beside the label column.
			pad, value = "", label+": "+value
		}
		v := cronDoc{width: d.width - len(pad)}
		v.text(value, cronRef{})
		for i, kind := 0, cronFieldLine; i < len(v.lines); i, kind, pad = i+1, cronWrapLine, strings.Repeat(" ", len(pad)) {
			d.lines = append(d.lines, cronLine{text: pad + v.lines[i].text, kind: kind})
		}
	}
}
func (d *cronDoc) heading(label string) {
	start := len(d.lines)
	d.text(label, cronRef{})
	for i := start; i < len(d.lines); i++ {
		d.lines[i].kind = cronHeadingLine
	}
}

// fields labels the first value once and aligns the rest beneath it.
func (d *cronDoc) fields(label string, values []string) {
	if len(values) == 0 {
		return
	}
	d.field(label, values[0])
	for _, v := range values[1:] {
		d.text(strings.Repeat(" ", d.labelWidth+1)+v, cronRef{})
	}
}
func (d *cronDoc) section(label string) {
	d.text("", cronRef{})
	d.heading(label)
}
func (d *cronDoc) json(value any) {
	b, err := json.Marshal(value, jsontext.WithIndent("  "))
	if err != nil {
		d.text(err.Error(), cronRef{})
		return
	}
	d.text(string(b), cronRef{})
}

func cronDetail(m Model, ref cronRef) (string, string, []cronLine) {
	d := cronDoc{width: m.width - 2, labelWidth: []int{0, 9, 11, 8}[ref.kind]}
	p := cronData{}
	if m.cron.data != nil {
		p = *m.cron.data
	}
	name := ""
	switch ref.kind {
	case cronJobs:
		if j := p.job(ref.uid); j != nil {
			name = j.Name
			r, ok := cronJobResponsibility(*j)
			cronResponsibilityFields(&d, j.Author, j.Definition.Version, r, ok)
			d.field("State", cronJobState(*j))
			d.field("Schedule", cronScheduleDetail(j.Definition.Trigger))
			if label, times := cronNextRuns(p, *j, renderNow()); len(times) > 0 && j.DeletedAt == nil {
				d.fields(label, times)
			}
			d.field("Action", cronAction(p, *j))
			if text := observedRuntimesLine(m.cron, *j); text != "" {
				d.field("Observed runtimes", text)
			}
			if uid := deref(j.Definition.Action.WorkflowUID); uid != "" {
				cronDefinitionLink(&d, p, uid, "", "", true)
			}
			cronStatsField(&d, m.cronTopHistory())
			def := j.Definition
			if deref(def.Action.Prompt) != "" {
				d.section("Prompt")
				d.text(deref(def.Action.Prompt), cronRef{})
				def.Action.Prompt = nil
			}
			if deref(def.Action.Message) != "" {
				d.section("Message")
				d.text(deref(def.Action.Message), cronRef{})
				def.Action.Message = nil
			}
			d.section("Definition")
			d.json(def)
			cronJobRuns(&d, m.cronTopHistory(), ref.uid, m.cron.runEvents)
		}
	case cronRuns:
		runs, pinned := p.runs, ""
		if n := len(m.cron.stack); n > 0 && m.cron.stack[n-1].run != nil {
			runs, pinned = []generated.CronRun{*m.cron.stack[n-1].run}, " · loaded observation, kept on refresh"
		}
		if i := slices.IndexFunc(runs, func(r generated.CronRun) bool { return r.UID == ref.uid }); i >= 0 {
			r := runs[i]
			name = r.UID
			d.field("Status", cronRunStatus(r)+pinned)
			if r.Status == "running" && r.Staleness != nil {
				d.field("Stale at", r.Staleness.StaleAt.Format(time.RFC3339Nano))
			}
			if reason, ok := cronSummaryReason(r.Summary); ok {
				if cron.DropReason(reason) {
					reason += " (not launched)"
				}
				d.field("Reason", reason)
			}
			d.field("Occurrence", deref(r.OccurrenceKey))
			if trigger, derived := cron.RunTrigger(cron.Summary{Trigger: deref(r.Summary.Trigger)}, r.OccurrenceKey, r.StartedAt); trigger != "" {
				if derived {
					trigger += " (derived)"
				}
				d.field("Trigger", trigger)
			}
			d.field("Started", cronTime(r.StartedAt))
			d.field("Ended", cronTime(r.EndedAt))
			d.field("Recorded", r.CreatedAt.Format(time.RFC3339))
			d.field("Actor", authorname.Display(r.Actor))
			d.field("Executor", cronExecutor(r))
			d.field("Teammate", ownerText(r.Teammate))
			d.field("Issue", cronRunIssue(r))
			var sessions []string
			for _, session := range r.Summary.Sessions {
				label := session.Agent + " " + session.SessionID[:min(8, len(session.SessionID))]
				if session.Step != nil && *session.Step != "" {
					label += " · " + *session.Step
				}
				sessions = append(sessions, label)
			}
			if r.Summary.SessionsIncomplete != nil && *r.Summary.SessionsIncomplete {
				sessions = append(sessions, "incomplete")
			}
			d.fields("Sessions", sessions)
			switch {
			case p.projectErr != nil:
				// The existing project policy error already explains the unavailable state.
			case p.project.usage != nil && p.project.usage.Source != generated.CronUsageSourceAgentsView && p.project.usage.Source != generated.CronUsageSourceNone:
				cronUsageField(&d, cronUsage{err: errors.New("unsupported cron usage source")})
			case m.cron.usage.uid == r.UID:
				cronUsageField(&d, m.cron.usage)
			case p.project.usage != nil && p.project.usage.Source == generated.CronUsageSourceAgentsView && p.runsErr != nil:
				cronUsageField(&d, cronUsage{err: p.runsErr})
			}
			d.field("Log ref", deref(r.Summary.LogRef))
			cronSummaryDetails(&d, r.Summary)
			d.section("Message")
			d.text(cronSummaryMessage(r.Summary), cronRef{})
			if n := len(m.cron.stack); n > 0 && deref(r.IssueUID) != "" {
				cronRunCommentSection(&d, r, m.cron.stack[n-1].comment)
			}
			cronTranscriptSection(&d, m, deref(r.IssueUID), cronRunIssue(r))
			d.section("Recorded with")
			cronDefinitionLink(&d, p, deref(r.JobUID), deref(r.JobName), deref(r.DefinitionEventUID), false)
			cronDefinitionLink(&d, p, deref(r.WorkflowUID), deref(r.WorkflowName), deref(r.WorkflowDefinitionEventUID), true)
		}
	case cronWorkflows:
		if w := p.workflow(ref.uid); w != nil {
			name = w.Name
			r, ok := cronWorkflowResponsibility(*w)
			cronResponsibilityFields(&d, w.Author, w.Definition.Version, r, ok)
			if w.DeletedAt != nil {
				d.field("State", "archived")
			}
			d.field("Updated", cronTime(&w.UpdatedAt))
			d.section("About")
			d.text(deref(w.Definition.About), cronRef{})
			d.section("Input")
			d.text(deref(w.Definition.Input), cronRef{})
			d.section(fmt.Sprintf("Steps (%d)", len(w.Definition.Steps)))
			for _, step := range w.Definition.Steps {
				d.section(step.Key)
				d.field("Kind", step.Kind)
				d.field("After", strings.Join(step.After, ", "))
				d.field("Retries", fmt.Sprint(deref(step.Retries)))
				if text := deref(step.Command) + deref(step.Prompt); text != "" {
					d.text(text, cronRef{})
				}
				if len(step.Argv) > 0 {
					d.section("Argv")
					d.json(step.Argv)
				}
				if len(step.Options) > 0 {
					d.json(step.Options)
				}
			}
			if len(w.Definition.Options) > 0 {
				d.section("Options")
				d.json(w.Definition.Options)
			}
			jobs := p.workflowJobs(ref.uid)
			if p.jobsErr != nil {
				d.section("Used by · unavailable")
			} else {
				d.section(fmt.Sprintf("Used by (%d)", len(jobs)))
			}
			for _, j := range jobs {
				d.text(j.Name, cronRef{cronJobs, j.UID})
			}
			cronHistory(&d, p, ref)
		}
	}
	if name != "" && (ref.kind == cronJobs || ref.kind == cronRuns) {
		cronRequestDetails(&d, p, ref)
	}
	if name == "" {
		d.text("this "+[]string{"", "job", "run", "workflow"}[ref.kind]+" is no longer in the loaded data", cronRef{})
	}
	return cronTabNames[ref.kind] + " / " + sanitizeForLine(name), "", d.lines
}
func cronUsageField(d *cronDoc, u cronUsage) {
	switch {
	case u.err != nil:
		message := "unavailable: " + sanitizeForLine(u.err.Error())
		if !errors.Is(u.err, errCronPinnedSessionsChanged) {
			message += " · r: refresh"
		}
		if u.result == nil {
			d.field("Live cost", message)
			return
		}
		d.field("Live cost", cronusage.Total(*u.result)+" · last known (stale) · "+message)
		return
	case u.result == nil:
		d.field("Live cost", "loading…")
		return
	}
	usage := *u.result
	total := cronusage.Total(usage)
	if usage.SessionsIncomplete {
		total += " (session list incomplete)"
	}
	if u.loading {
		total += " · refreshing…"
	}
	lines := []string{total}
	for _, s := range usage.Sessions {
		if s.State != generated.RunSessionStatePriced {
			lines = append(lines, s.Agent+" "+s.SessionID[:min(8, len(s.SessionID))]+": "+cronusage.Session(s, usage.State == "partial"))
		}
	}
	d.fields("Live cost", lines)
}

func cronSummaryReason(s generated.SummaryResponse) (string, bool) {
	return cron.RunReason(cron.Summary{Reason: deref(s.Reason), Message: deref(s.Message)})
}

// Hide a legacy reason line only when redundant; conflicting evidence remains visible.
func cronSummaryMessage(s generated.SummaryResponse) string {
	message := deref(s.Message)
	line, rest, _ := strings.Cut(message, "\n")
	if reason, ok := cronSummaryReason(s); ok && line == "reason: "+reason {
		return rest
	}
	return message
}
func cronSummaryPreview(s generated.SummaryResponse) string {
	if reason := deref(s.Reason); reason != "" {
		message := cronSummaryMessage(s)
		if message == "" {
			return reason
		}
		return reason + " · " + message
	}
	return deref(s.Message)
}

func cronSummaryDetails(d *cronDoc, s generated.SummaryResponse) {
	if s.Usage != nil || s.InputTokens != nil || s.OutputTokens != nil {
		d.section("Usage")
		if s.InputTokens != nil || s.OutputTokens != nil {
			d.field("Tokens", fmt.Sprintf("%d input, %d output", deref(s.InputTokens), deref(s.OutputTokens)))
		}
	}
	if u := s.Usage; u != nil {
		d.field("Model", u.Model)
		if u.CacheReadTokens != nil || u.CacheWriteTokens != nil {
			d.field("Cache", fmt.Sprintf("%d read, %d write", deref(u.CacheReadTokens), deref(u.CacheWriteTokens)))
		}
		if u.CostMicros != nil {
			cost := *u.CostMicros
			fraction := strings.TrimRight(fmt.Sprintf("%06d", cost%1000000), "0")
			fraction += strings.Repeat("0", max(2-len(fraction), 0))
			d.field("Cost", fmt.Sprintf("%d.%s %s", cost/1000000, fraction, deref(u.Currency)))
		}
	}
	if s.Steps != nil {
		d.section(fmt.Sprintf("Steps (%d)", len(s.Steps)))
		for i, step := range s.Steps {
			if i > 0 {
				d.text("", cronRef{})
			}
			fields := cronDoc{width: max(d.width-2, 1), labelWidth: d.labelWidth}
			fields.heading(step.Key + " · " + step.Status)
			if deref(step.Attempts) > 0 {
				fields.field("Attempts", fmt.Sprint(deref(step.Attempts)))
			}
			if step.ExitCode != nil {
				fields.field("Exit", fmt.Sprint(*step.ExitCode))
			}
			fields.field("Reason", deref(step.Reason))
			start, startErr := time.Parse(time.RFC3339Nano, deref(step.StartedAt))
			end, endErr := time.Parse(time.RFC3339Nano, deref(step.EndedAt))
			duration := end.Sub(start)
			if startErr == nil && endErr == nil && !cronStepSubnanosecond.MatchString(deref(step.StartedAt)) && !cronStepSubnanosecond.MatchString(deref(step.EndedAt)) && start.Add(duration).Equal(end) {
				fields.field("Duration", duration.String())
			} else {
				fields.field("Started", deref(step.StartedAt))
				fields.field("Ended", deref(step.EndedAt))
			}
			fields.field("Message", deref(step.Message))
			for _, line := range fields.lines {
				line.text = "  " + line.text
				d.lines = append(d.lines, line)
			}
		}
	}
}

// cronDefinitionLink names a definition as currently loaded, else by the name
// the run recorded, so a deleted job or workflow still reads by name, else by
// its bare UID.
func cronDefinitionLink(d *cronDoc, p cronData, uid, recordedName, revision string, workflow bool) {
	if uid == "" {
		return
	}
	name, event, kind := cmp.Or(recordedName, uid), "", cronJobs
	if workflow {
		kind = cronWorkflows
		// Archived definitions read the same whether or not a lists them.
		if w := p.workflow(uid); w != nil && w.DeletedAt == nil {
			name, event = w.Name, w.DefinitionEventUID
		}
	} else if j := p.job(uid); j != nil && j.DeletedAt == nil {
		name, event = j.Name, j.DefinitionEventUID
	}
	label := []string{"", "Job", "", "Workflow"}[kind] + ": " + name
	readErr := p.jobsErr
	if workflow {
		readErr = p.workflowsErr
	}
	if readErr != nil {
		d.text(label+" · unavailable", cronRef{})
		return
	}
	if event == "" {
		d.text(label+" · no longer defined", cronRef{})
		return
	}
	if revision != "" && revision != event {
		label += " · current definition changed since this run"
	}
	d.text(label, cronRef{kind, uid})
}

func cronHistory(d *cronDoc, p cronData, ref cronRef) {
	d.section("Run history from the latest 100 project runs")
	if p.runsErr != nil {
		d.section("Loaded runs · unavailable")
		return
	}
	runs := cronProjectObservations(p.runs, ref)
	d.text(cronObservationSummary(runs, p.skippedLeftOut), cronRef{})
	d.section("Loaded run links · newest 100")
	for _, r := range runs {
		d.text(cronRunStatus(r)+" · "+r.CreatedAt.Format(time.RFC3339)+" · "+cronRunAttribution(r)+" · "+cronSummaryPreview(r.Summary), cronRef{cronRuns, r.UID})
	}
}

func cronHelpRows(m Model) [][]helplayout.HelpItem {
	if m.modal != modalNone {
		return m.activeModalHelpRows()
	}
	return modalFirstHelpRows(m.modal, [][]helplayout.HelpItem{cronKeyRows(m)})
}

func cronKeyRows(m Model) []helplayout.HelpItem {
	open, back := "open", "kata"
	jobScope := m.cronJobsScope() || (m.cron.help && !m.scope.allProjects && m.scope.projectID != 0)
	workflowScope := m.cronScope(cronWorkflows)
	if len(m.cron.stack) > 0 {
		open, back = "follow", "back"
	}
	rows := []helplayout.HelpItem{
		{Key: "j/k", Description: "move"},
		{Key: "↵/l", Description: open},
		{Key: "h/esc", Description: back},
		{Key: "r", Description: "refresh"},
		{Key: "1-4", Description: "tabs"},
		{Key: "?", Description: "help"},
		{Key: "q", Description: "quit"},
	}
	if len(m.cron.stack) == 0 {
		rows = slices.Insert(rows, 2, helplayout.HelpItem{Key: "/", Description: "filter"})
		rows = append(rows, helplayout.HelpItem{Key: "Tab/S-Tab", Description: "cycle tabs"})
	}
	if jobScope || workflowScope {
		rows = slices.Insert(rows, 3, helplayout.HelpItem{Key: "n/e", Description: "new/edit"})
		at := 4
		if jobScope && m.cron.data != nil && slices.Contains(m.cron.data.project.controls, "job_pause") && (m.cron.help || m.cronEnabledAvailable()) {
			rows = slices.Insert(rows, at, helplayout.HelpItem{Key: "p", Description: "pause/resume"})
			at++
		}
		if archive, ok := m.cronArchiveAvailable(); ok {
			rows = slices.Insert(rows, at, helplayout.HelpItem{Key: "x", Description: archive.dialogVerbLower()})
			at++
		} else if m.cron.help {
			rows = slices.Insert(rows, at, helplayout.HelpItem{Key: "x", Description: "archive/restore"})
			at++
		}
		if m.cron.help || m.cronArchivedToggleAvailable() {
			rows = slices.Insert(rows, at, helplayout.HelpItem{Key: "a", Description: "archived"})
		}
	}
	if m.cronJobStatusAvailable() && !m.cron.filtering {
		rows = slices.Insert(rows, 3, helplayout.HelpItem{Key: "s", Description: "status"})
	}
	if m.cron.data != nil {
		if jobScope && slices.Contains(m.cron.data.project.controls, "run_request") && (m.cron.help || m.cronRunRequestAvailable()) {
			rows = append(rows, helplayout.HelpItem{Key: "R", Description: "request run"})
		}
		if slices.Contains(m.cron.data.project.controls, "cancel_request") && (m.cron.help || m.cron.tab == cronRuns || len(m.cron.stack) > 0 && m.cron.stack[len(m.cron.stack)-1].ref.kind == cronRuns) {
			rows = append(rows, helplayout.HelpItem{Key: "X", Description: "request cancel"})
		}
	}
	return rows
}

// cronNoticeRows reserves the rows appendNonListDetailExtras adds below the cron screen.
func cronNoticeRows(m Model) int {
	if notices := m.appendNonListDetailExtras(""); notices != "" {
		return strings.Count(notices, "\n") + 1
	}
	return 0
}

func cronRenderErrors(m Model) []string {
	errors := []string{}
	if m.cron.data != nil {
		for _, read := range []struct {
			name string
			err  error
		}{
			{"project policy", m.cron.data.projectErr},
			{"jobs", m.cron.data.jobsErr},
			{"workflows", m.cron.data.workflowsErr},
			{"runs", m.cron.data.runsErr},
		} {
			if read.err != nil {
				errors = append(errors, errorStyle.Render(truncate(sanitizeForLine(read.name+": "+read.err.Error()), m.width)))
			}
		}
	}
	return errors
}

func cronListViewportRows(m Model, header string, errors []string) int {
	bodyRows := 3 // tab header, stats line, and the spacer below them
	if header != "" {
		bodyRows++
	}
	if cronProjectBanner(m) != "" {
		bodyRows++
	}
	return max(m.height-bodyRows-max(len(errors), 1)-helpLines(cronHelpRows(m), m.width)-cronNoticeRows(m), 1)
}

func renderCron(m Model) string {
	if m.scope.allProjects || m.scope.projectID == 0 {
		body := []string{renderTabHeader(m.width, m.cron.tab, m.scope, kataVersion, m.chrome().daemon), "", "Press P to pick a project, then 2 for Jobs, 3 for Runs, or 4 for Workflows."}
		help := cronHelpRows(m)
		for range max(m.height-len(body)-helpLines(help, m.width)-cronNoticeRows(m), 1) {
			body = append(body, "")
		}
		return strings.Join(append(body, renderFooterHelpTable(help, m.width)), "\n")
	}
	title, header, lines := cronScreen(m)
	help := cronHelpRows(m)
	errors := cronRenderErrors(m)
	query := m.cron.lists[m.cron.tab].query
	left, right := title, ""
	if len(m.cron.stack) == 0 {
		left, right = "/ search", title
		if query != "" || m.cron.filtering {
			left = "/" + query
		}
		if m.cron.filtering {
			left += "▏"
			if overflow := runewidth.StringWidth(left) - titleBarInnerWidth(m.width); overflow > 0 {
				left = "/" + runewidth.TruncateLeft(left, overflow+1, "")
			}
		}
		if m.cron.out {
			right += " · loading…"
		}
	} else if query != "" {
		right = "/" + query
	} else if m.cron.out || (m.cronTopHistory() != nil && m.cronTopHistory().out) {
		right = "loading…"
	}
	body := []string{
		renderTabHeader(m.width, m.cron.tab, m.scope, kataVersion, m.chrome().daemon),
	}
	if banner := cronProjectBanner(m); banner != "" {
		body = append(body, banner)
	}
	body = append(body,
		statsLineStyle.Render(padLeftRightInside(left, right, titleBarInnerWidth(m.width))),
		"",
	)
	if header != "" {
		body = append(body, tableHeaderStyle.Render("  "+header))
	}
	budget := cronListViewportRows(m, header, errors)
	cursor := min(max(*m.cronCursor(), 0), max(len(lines)-1, 0))
	start, end := windowBounds(len(lines), cursor, budget)
	if len(lines) == 0 {
		empty := "no " + cronTabNames[m.cron.tab]
		if m.cronJobStatusAvailable() && m.cron.jobStatus != "" {
			empty += " with status " + m.cron.jobStatus
		}
		switch {
		case m.cron.data == nil:
			empty = "loading cron data…"
		case m.cron.data.readError(m.cron.tab) != nil:
			empty = cronTabNames[m.cron.tab] + " unavailable: see error below"
		case query != "":
			empty += " match " + fmt.Sprintf("%q", query)
		case m.cron.tab == cronRuns && m.cron.data.skippedLeftOut:
			empty = "no runs loaded. " + cronSkippedHint
		}
		for _, line := range termtext.Wrap(sanitizeForDisplay(empty), max(m.width, 1)) {
			body = append(body, line)
			budget--
		}
	}
	stripe := true
	for _, line := range lines[:start] {
		stripe = stripe != (line.kind == cronFieldLine)
	}
	for i := start; i < end; i++ {
		line := lines[i]
		stripe = stripe != (line.kind == cronFieldLine)
		prefix := "  "
		style := normalRowStyle
		if stripe && strings.TrimSpace(line.text) != "" {
			style = altRowStyle
		}
		if line.kind == cronHeadingLine {
			style = detailSectionHeaderStyle
		}
		if line.target.uid != "" && len(m.cron.stack) > 0 {
			style = helpKeyStyle
		}
		if i == cursor {
			prefix = "▶ "
			style = cursorRowStyle
		}
		body = append(body, style.Render(padToWidth(prefix+line.text, m.width)))
		budget--
	}
	for range max(budget, 0) {
		body = append(body, "")
	}
	if len(errors) == 0 {
		errors = append(errors, "")
	}
	body = append(body, errors...)
	body = append(body, renderFooterHelpTable(help, m.width))
	return strings.Join(body, "\n")
}
func cronHelp(m Model) string {
	intro := []string{
		"A job is a schedule plus an action.",
		"A workflow is a named list of steps jobs can run.",
		"A run records what the executor reports and which version of the job or workflow it used.",
		"kata cron --help shows creation examples.",
	}
	for i, s := range intro {
		intro[i] = strings.Join(termtext.Wrap(s, max(m.width, 1)), "\n")
	}
	body := []string{
		renderTabHeader(m.width, m.cron.tab, m.scope, kataVersion, m.chrome().daemon),
		"",
		strings.Join(intro, "\n"),
		"",
	}
	body = append(body, renderHelpGroup([]helpSection{{title: "Cron keys", rows: cronKeyRows(m)}}))
	return strings.Join(body, "\n")
}

func cronProjectBanner(m Model) string {
	if m.cron.data == nil || m.cron.data.project.pause == nil {
		return ""
	}
	pause := m.cron.data.project.pause
	text := "Project cron paused"
	if pause.Invalid {
		text += " · invalid policy; use kata cron resume to clear"
	} else {
		text += " · " + pause.PausedBy
		if pause.Reason != "" {
			text += " · " + pause.Reason
		}
	}
	return errorStyle.Render(truncate(sanitizeForLine(text), m.width))
}

// runtimeAdapter is the exact options.adapter selector; blank means none.
func runtimeAdapter(job generated.CronJob) string {
	adapter, _ := job.Definition.Options["adapter"].(string)
	if strings.TrimSpace(adapter) == "" {
		return ""
	}
	return adapter
}

func observedRuntimeCount(runtimes []generated.Runtime, job generated.CronJob) int {
	adapter := runtimeAdapter(job)
	count := 0
	for _, runtime := range runtimes {
		if runtime.Status == generated.CronRuntimeLive && (adapter == "" || runtime.Adapter == adapter) {
			count++
		}
	}
	return count
}

func isHTTPNotFound(err error) bool {
	apiErr, ok := errors.AsType[*APIError](err)
	return ok && apiErr.Status == http.StatusNotFound
}

// observedRuntimesLine adds the last read outcome to an execute job's inventory
// text. It is empty until a read was attempted. Transport errors stay out of it.
func observedRuntimesLine(state cronState, job generated.CronJob) string {
	switch {
	case job.Definition.Action.Kind != "execute" || (state.runtimes == nil && state.runtimesErr == nil):
		return ""
	case isHTTPNotFound(state.runtimesErr):
		return "unsupported (daemon does not report runtimes)"
	case state.runtimes == nil:
		return "unavailable (inventory read failed)"
	case state.runtimesErr != nil:
		return observedRuntimesText(state.runtimes, job) + " · last refresh failed"
	}
	return observedRuntimesText(state.runtimes, job)
}

// observedRuntimesText describes the retained inventory for an execute job.
func observedRuntimesText(inventory *generated.RuntimeInventory, job generated.CronJob) string {
	if len(inventory.Runtimes) == 0 {
		return "unknown (no retained observation history) as of last successful inventory read"
	}
	count, noun, qualifier := observedRuntimeCount(inventory.Runtimes, job), "runtimes", "live"
	if count == 1 {
		noun = "runtime"
	}
	if runtimeAdapter(job) != "" {
		qualifier = "matching live"
	}
	return fmt.Sprintf("%d %s %s here as of last successful inventory read", count, qualifier, noun)
}
