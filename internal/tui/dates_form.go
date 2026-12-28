package tui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/tui/schedtext"
	"go.kenn.io/kata/internal/tui/tuiclient"
)

type datesAPI interface {
	SetDates(ctx context.Context, projectID int64, ref string, in tuiclient.DatesInput) (*tuiclient.MutationResp, error)
}

// datesFormState is what a Dates form needs beyond its fields: the revision it
// read and the raw dates it was opened with (a field left alone is never written,
// so a stored time keeps its time).
type datesFormState struct {
	revision  int64
	scheduled string
	deadline  string
}

const datesChangedMessage = "The issue changed since the form opened; nothing was written. The form now shows the current dates."

func newDatesForm(target formTarget, issue tuiclient.Issue) inputState {
	s := inputState{
		kind:   inputDatesForm,
		title:  fmt.Sprintf("dates of #%s", target.issueShortID),
		target: target,
	}
	for _, f := range []struct {
		id    fieldID
		label string
	}{{fieldScheduled, "Scheduled"}, {fieldDeadline, "Deadline"}} {
		input := textinput.New()
		input.Prompt = ""
		input.Placeholder = "none"
		input.Blur()
		s.fields = append(s.fields, inputField{id: f.id, kind: fieldSingleLine, input: input, label: f.label})
	}
	s = s.loadDates(issue)
	_ = s.fields[0].focus()
	return s
}

// loadDates fills the form from issue and records the revision a save is
// guarded on.
func (s inputState) loadDates(issue tuiclient.Issue) inputState {
	s.dates.revision = issue.Revision
	s.dates.scheduled, s.dates.deadline = issue.ScheduledOn(), issue.DeadlineOn()
	for i := range s.fields {
		switch s.fields[i].id {
		case fieldScheduled:
			s.fields[i].setValue(s.dates.scheduled)
		case fieldDeadline:
			s.fields[i].setValue(s.dates.deadline)
		}
	}
	return s
}

// datesInputFromForm reads the form into the keys a save writes. A field left
// as opened writes nothing; a refused field is reported by label.
func datesInputFromForm(s inputState, now time.Time, actor string) (tuiclient.DatesInput, error) {
	in := tuiclient.DatesInput{Actor: actor, IfMatchRevision: s.dates.revision, Set: map[string]*string{}}
	for _, f := range []struct {
		id     fieldID
		label  string
		key    string
		opened string
	}{
		{fieldScheduled, "Scheduled", api.MetadataKeyScheduledOn, s.dates.scheduled},
		{fieldDeadline, "Deadline", api.MetadataKeyDeadlineOn, s.dates.deadline},
	} {
		text := s.fieldValue(f.id)
		if text == f.opened {
			continue
		}
		value, err := schedtext.ResolveDate(text, now)
		if err != nil {
			return tuiclient.DatesInput{}, errors.New(f.label + " " + err.Error() + ".")
		}
		if value == f.opened {
			continue
		}
		if value == "" {
			in.Set[f.key] = nil
		} else {
			in.Set[f.key] = &value
		}
	}
	return in, nil
}

func (m Model) routeDatesKey(msg tea.KeyPressMsg) (Model, tea.Cmd, bool) {
	if !m.keymap.SetDates.matches(msg) {
		return m, nil, false
	}
	target, issue, ok := m.activeIssueTarget()
	if !ok {
		return m, nil, true
	}
	m.list = m.list.cancelPriorityPrompt()
	m.nextFormGen++
	m.input = newDatesForm(target, issue)
	m.input.formGen = m.nextFormGen
	return m, nil, true
}

func (m Model) commitDatesForm() (Model, tea.Cmd) {
	in, err := datesInputFromForm(m.input, m.toastNow(), m.list.actor)
	if err != nil {
		m.input.err = err.Error()
		return m, nil
	}
	if len(in.Set) == 0 {
		return m.cancelInput()
	}
	m.input.saving = true
	m.input.err = ""
	return m, withConnGen(dispatchFormSetDates(m.api, m.input.target, in, m.input.formGen), m.connGen)
}

func dispatchFormSetDates(apiClient any, target formTarget, in tuiclient.DatesInput, formGen int64) tea.Cmd {
	return func() tea.Msg {
		writer, ok := apiClient.(datesAPI)
		if !ok {
			return mutationDoneMsg{
				origin: "form", kind: "dates", formGen: formGen,
				err: errors.New("TUI client does not support editing dates"),
			}
		}
		ctx, cancel := tuiclient.RequestContext(writer)
		defer cancel()
		resp, err := writer.SetDates(ctx, target.projectID, target.issueShortID, in)
		if isRevisionConflict(err) {
			resp = withCurrentIssue(ctx, apiClient, target, resp)
		}
		return mutationDoneMsg{
			origin: "form", gen: target.detailGen, kind: "dates", formGen: formGen,
			resp: resp, err: err,
		}
	}
}

func isRevisionConflict(err error) bool {
	apiErr, ok := errors.AsType[*tuiclient.APIError](err)
	return ok && apiErr != nil && apiErr.Status == http.StatusPreconditionFailed
}

// withCurrentIssue attaches the issue as the daemon holds it now to a refused
// save, so the form can show the values that beat it. When the read fails the
// response is returned unchanged and the form reports the refusal as it is.
func withCurrentIssue(ctx context.Context, apiClient any, target formTarget, resp *tuiclient.MutationResp) *tuiclient.MutationResp {
	reader, ok := apiClient.(interface {
		ReadIssue(context.Context, int64, string) (*tuiclient.IssueDetail, error)
	})
	if !ok {
		return resp
	}
	detail, err := reader.ReadIssue(ctx, target.projectID, target.issueShortID)
	if err != nil || detail == nil || detail.Issue == nil {
		return resp
	}
	if resp == nil {
		resp = &tuiclient.MutationResp{}
	}
	resp.Issue = detail.Issue
	return resp
}

// reloadDatesForm is the answer to a refused save: the form stays open, shows
// the current dates, and the next save is guarded on the revision just read.
func (m Model) reloadDatesForm(current tuiclient.Issue) Model {
	m.input = m.input.loadDates(current)
	m.input.saving = false
	m.input.err = datesChangedMessage
	if m.detail.issue != nil && m.detail.issue.UID == current.UID {
		*m.detail.issue = current
	}
	m, _ = m.refreshListDay(func(lm listModel) listModel { return lm.withCurrentIssue(current) })
	return m
}

// withCurrentIssue refreshes conflict-owned fields while keeping list projections.
func (lm listModel) withCurrentIssue(current tuiclient.Issue) listModel {
	if lm.rows != nil {
		lm.rows.rows = nil
	}
	for _, issues := range [][]tuiclient.Issue{lm.issues, lm.ranked.hits} {
		for i := range issues {
			if issues[i].UID == current.UID {
				issues[i] = withCurrentDates(issues[i], current)
			}
		}
	}
	return lm
}

func withCurrentDates(issue, current tuiclient.Issue) tuiclient.Issue {
	issue.Metadata, issue.Revision = current.Metadata, current.Revision
	issue.Status, issue.ClosedAt = current.Status, current.ClosedAt
	issue.ScheduledOnDate, issue.DeadlineOnDate = current.ScheduledOnDate, current.DeadlineOnDate
	return issue
}

// renderDatesForm lays out the two date fields, each with the day its text
// resolves to underneath.
func renderDatesForm(s inputState, innerW int, now time.Time) string {
	parts := []string{titleStyle.Render(s.title)}
	for idx := range s.fields {
		parts = append(parts, renderNewIssueField(s, idx, innerW))
		parts = append(parts, subtleStyle.Render(sanitizeForDisplay(schedtext.DatePreview(s.fields[idx].value(), now))))
	}
	if status := renderFormStatus(s); status != "" {
		parts = append(parts, status)
	}
	parts = append(parts, renderDatesFooter(s, innerW))
	return modalBoxStyle.Width(innerW+2).Padding(0, 1).Render(strings.Join(parts, "\n"))
}

func renderDatesFooter(s inputState, innerW int) string {
	if s.saving {
		return statusStyle.Render("saving…")
	}
	keys, formats := "ctrl+o save · esc cancel · tab next", "blank clears · today, tomorrow, +3d, +2w"
	if len(keys) > innerW {
		return subtleStyle.Render("ctrl+o save · esc cancel")
	}
	if len(formats) > innerW {
		return subtleStyle.Render(keys)
	}
	return subtleStyle.Render(formats + "\n" + keys)
}
