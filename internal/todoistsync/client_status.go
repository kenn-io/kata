package todoistsync

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
	"go.kenn.io/kata/internal/todoistsync/todoistapi"
)

// StatusSession reads task status and writes it with Todoist's close and reopen operations.
type StatusSession interface {
	ReadStatus(context.Context, Config, StatusTarget) (issuesync.StatusObservation, error)
	WriteStatus(ctx context.Context, c Config, t StatusTarget, desired string, admit func() error) (issuesync.StatusObservation, error)
}

// StatusTarget names one mapped task, its last verified status observation,
// and whether its Kata issue is closed.
type StatusTarget struct {
	ID           string
	Prior        *db.IssueStatusObservation
	NativeClosed bool
}

// cutRawStatus splits a saved raw status, such as "open#2026-03-20", into the
// status and the occurrence date of a repeating task that Kata last imported.
func cutRawStatus(o *db.IssueStatusObservation) (status, importedDate string) {
	if o == nil || o.Raw == nil {
		return "", ""
	}
	status, importedDate, _ = strings.Cut(*o.Raw, "#")
	return status, importedDate
}

// clockAllowance extends completion lookups past the local clock. Todoist dates
// completions with its own clock, and a slower local clock would hide them.
const clockAllowance = 24 * time.Hour

// historyOverlap matches the cursor overlap used by the other issue sync providers.
const historyOverlap = 2 * time.Minute

// activeTask reads one task. Todoist serves only active tasks here, so found
// is false for completed tasks. A task Todoist returns deleted or in another
// project is out of scope and blocks instead of reading as missing.
func (s *clientSession) activeTask(ctx context.Context, c Config, id string) (Task, bool, error) {
	resp, err := s.api.GetTaskAPIV1TasksTaskIDGetWithResponse(ctx, &todoistapi.GetTaskAPIV1TasksTaskIDGetRequestOptions{
		PathParams: &todoistapi.GetTaskAPIV1TasksTaskIDGetPath{TaskID: url.PathEscape(id)},
	})
	if resp != nil && resp.StatusCode == http.StatusNotFound {
		return Task{}, false, nil
	}
	if err := responseError(err, "read Todoist task"); err != nil {
		return Task{}, false, err
	}
	if resp == nil || resp.JSON200 == nil || len(resp.Body) == 0 {
		return Task{}, false, emptyResponse("read Todoist task")
	}
	t := taskFrom(*resp.JSON200, c.historyFloor())
	if t.Deleted || t.ProjectID != c.ProjectID {
		return Task{}, false, blocked("Todoist task was deleted or moved out of the selected project")
	}
	return t, true, nil
}

// completedTask finds a task that is no longer active in completion history.
// A task last seen open is searched from just before that observation; other
// lookups start at the history floor. It never infers completion from
// disappearance, and a task that reopens during the history read stays open.
func (s *clientSession) completedTask(ctx context.Context, c Config, t StatusTarget) (Task, error) {
	var since time.Time
	// Only an open observation bounds the completion. A closed task may have
	// been edited after completion, so its version can follow completed_at.
	if status, _ := cutRawStatus(t.Prior); status == "open" {
		since = t.Prior.Version.Add(-historyOverlap)
	}
	history, err := s.completed(ctx, c, since, time.Now().Add(clockAllowance))
	if err != nil {
		return Task{}, err
	}
	if row, found, err := s.activeTask(ctx, c, t.ID); err != nil || found {
		return row, err
	}
	for _, row := range mergeTasks(nil, history) {
		if row.ID == t.ID {
			return row, nil
		}
	}
	return Task{}, blocked("Todoist task is missing, deleted, moved or completed before the history floor")
}

func (s *clientSession) currentTask(ctx context.Context, c Config, t StatusTarget) (Task, error) {
	row, found, err := s.activeTask(ctx, c, t.ID)
	if err != nil || found {
		return row, err
	}
	return s.completedTask(ctx, c, t)
}

func observation(row Task) issuesync.StatusObservation {
	raw := "open"
	o := issuesync.StatusObservation{Status: "open", Version: row.UpdatedAt.Truncate(time.Millisecond)}
	if row.Checked {
		raw = "closed"
		o.Status = "closed"
		o.ClosedReason = "done"
		if row.CompletedAt != nil {
			o.ClosedAt = new(row.CompletedAt.Truncate(time.Millisecond))
		}
	}
	o.RawStatus = &raw
	return o
}

// observationAfter keeps a fresh read from going backwards. With a null
// update time, a reopened task falls back to an older timestamp than the
// stored observation, and the status store would reject it. A repeating task
// keeps the date of the occurrence Kata imported: only a content import may
// move it, because that import also reopens the issue.
func observationAfter(row Task, prior *db.IssueStatusObservation) issuesync.StatusObservation {
	o := observation(row)
	if _, date := cutRawStatus(prior); row.Recurring && date != "" {
		*o.RawStatus += "#" + date
	}
	if prior == nil || o.Version.After(prior.Version) {
		return o
	}
	o.Version = prior.Version
	if prior.Raw == nil || *prior.Raw != *o.RawStatus {
		o.Version = prior.Version.Add(time.Millisecond)
	}
	return o
}

// ReadStatus reports a task's current status. Todoist returns 404 for both
// completed and deleted tasks, so a task last seen closed reuses that result
// without another history scan only while its Kata issue is closed too.
func (s *clientSession) ReadStatus(ctx context.Context, c Config, t StatusTarget) (issuesync.StatusObservation, error) {
	row, found, err := s.activeTask(ctx, c, t.ID)
	if err != nil {
		return issuesync.StatusObservation{}, err
	}
	if !found {
		if status, _ := cutRawStatus(t.Prior); t.NativeClosed && status == "closed" {
			return issuesync.StatusObservation{RawStatus: t.Prior.Raw, Status: "closed", ClosedReason: "done", Version: t.Prior.Version}, nil
		}
		if row, err = s.completedTask(ctx, c, t); err != nil {
			return issuesync.StatusObservation{}, err
		}
	}
	return observationAfter(row, t.Prior), nil
}

// WriteStatus closes or reopens one task. It refuses writes that Todoist
// applies to more than this task: closing a task with subtasks completes them,
// closing a recurring task moves it to its next date, and reopening restores
// the task's parent tasks and archived section. A lost or unverified response
// stays ambiguous; the next attempt starts with reads.
func (s *clientSession) WriteStatus(ctx context.Context, c Config, t StatusTarget, desired string, admit func() error) (issuesync.StatusObservation, error) {
	var zero issuesync.StatusObservation
	row, err := s.currentTask(ctx, c, t)
	if err != nil {
		return zero, err
	}
	observed := observationAfter(row, t.Prior)
	if observed.Status == desired {
		return observed, nil
	}
	if row.Recurring && desired == "open" {
		return zero, blocked("Kata can't reopen repeating Todoist tasks; reopen it in Todoist")
	}
	if row.Recurring {
		return zero, blocked("Kata can't complete repeating Todoist tasks; if you haven't completed this occurrence in Todoist, complete it there")
	}
	if desired == "closed" {
		children, err := s.activeTasks(ctx, c, t.ID)
		if err != nil {
			return zero, err
		}
		if len(children) > 0 {
			return zero, blocked("Todoist close would complete subtasks; complete this task in Todoist")
		}
	} else {
		if row.ParentID != "" {
			return zero, blocked("Todoist reopen would restore parent tasks; reopen this task in Todoist")
		}
		if row.SectionID != "" {
			if err := s.activeSection(ctx, row.SectionID); err != nil {
				return zero, err
			}
		}
	}
	if err := admit(); err != nil {
		return zero, err
	}
	traced, sent := issuesync.TrackRequestWrite(ctx)
	var resp *http.Response
	if desired == "closed" {
		r, callErr := s.api.CloseTaskAPIV1TasksTaskIDClosePostWithResponse(traced, &todoistapi.CloseTaskAPIV1TasksTaskIDClosePostRequestOptions{
			PathParams: &todoistapi.CloseTaskAPIV1TasksTaskIDClosePostPath{TaskID: url.PathEscape(t.ID)},
		})
		if r != nil {
			resp = r.HTTPResponse
		}
		err = callErr
	} else {
		r, callErr := s.api.ReopenTaskAPIV1TasksTaskIDReopenPostWithResponse(traced, &todoistapi.ReopenTaskAPIV1TasksTaskIDReopenPostRequestOptions{
			PathParams: &todoistapi.ReopenTaskAPIV1TasksTaskIDReopenPostPath{TaskID: url.PathEscape(t.ID)},
		})
		if r != nil {
			resp = r.HTTPResponse
		}
		err = callErr
	}
	// Todoist documents 204 as the success answer, which the generated client
	// reports as an error. The read below verifies any accepted write.
	if err != nil && (resp == nil || resp.StatusCode < 200 || resp.StatusCode > 299) {
		return zero, writeError(resp, sent())
	}
	before := &db.IssueStatusObservation{Raw: observed.RawStatus, Version: observed.Version}
	verified, err := s.ReadStatus(ctx, c, StatusTarget{ID: t.ID, Prior: before})
	if err != nil || verified.Status != desired {
		return zero, &issuesync.StatusError{Message: "Todoist status write could not be verified", Ambiguous: true}
	}
	return verified, nil
}

// writeError classifies a failed close or reopen. Without a response, the
// write is ambiguous once its request was sent.
func writeError(resp *http.Response, sent bool) error {
	if resp == nil {
		return &issuesync.StatusError{Message: "Todoist status write response was lost", Ambiguous: sent}
	}
	code := resp.StatusCode
	return &issuesync.StatusError{
		Message:    fmt.Sprintf("Todoist status write failed (HTTP %d)", code),
		HTTPStatus: code,
		Ambiguous:  code >= 500,
		Blocked:    code >= 300 && code < 500 && code != http.StatusConflict && code != http.StatusTooManyRequests,
		RetryAfter: retryAfter(resp.Header.Get("Retry-After")),
	}
}

// activeSection refuses a reopen that would restore an archived section.
func (s *clientSession) activeSection(ctx context.Context, id string) error {
	resp, err := s.api.GetSectionAPIV1SectionsSectionIDGetWithResponse(ctx, &todoistapi.GetSectionAPIV1SectionsSectionIDGetRequestOptions{
		PathParams: &todoistapi.GetSectionAPIV1SectionsSectionIDGetPath{SectionID: url.PathEscape(id)},
	})
	if err := responseError(err, "read Todoist section"); err != nil {
		return err
	}
	if resp == nil || resp.JSON200 == nil || len(resp.Body) == 0 {
		return emptyResponse("read Todoist section")
	}
	if resp.JSON200.IsArchived || resp.JSON200.IsDeleted {
		return blocked("Todoist reopen would restore an archived section; reopen this task in Todoist")
	}
	return nil
}

var _ StatusSession = (*clientSession)(nil)
