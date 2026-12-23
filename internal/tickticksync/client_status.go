package tickticksync

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"go.kenn.io/kata/internal/issuesync"
)

// StatusTarget carries a task's last import, last recorded raw status, and the
// time of its pending local close or reopen.
type StatusTarget struct {
	ID              string
	Imported        TaskVersion
	SourceUpdatedAt *time.Time
	ImportedAt      time.Time
	PendingAt       time.Time
	Observed        string
}

// StatusSession delivers only completion, with admission after shared pacing.
type StatusSession interface {
	ReadStatus(context.Context, StatusTarget) (issuesync.StatusObservation, error)
	WriteStatus(context.Context, StatusTarget, string, func() error) (issuesync.StatusObservation, error)
}

func statusObservation(t Task, firstDue, at time.Time) (issuesync.StatusObservation, error) {
	if t.Status == nil || (*t.Status != 0 && *t.Status != 2) || t.Kind == "NOTE" {
		return issuesync.StatusObservation{}, blocked("TickTick task is abandoned or unavailable")
	}
	raw := taskStatusRaw(t, firstDue, taskDue(t))
	obs := issuesync.StatusObservation{RawStatus: &raw, Status: "open", Version: at.UTC().Truncate(time.Millisecond)}
	if *t.Status == 2 {
		obs.Status = "closed"
		obs.ClosedReason = "done"
		obs.ClosedAt = new(obs.Version)
	}
	return obs, nil
}

// ReadStatus reads one task. The adapter checks project policy once when the
// status pass opens; WriteStatus rechecks it before every completion.
func (s *clientSession) ReadStatus(ctx context.Context, target StatusTarget) (issuesync.StatusObservation, error) {
	t, err := s.readTask(ctx, target.ID)
	if err != nil {
		return issuesync.StatusObservation{}, statusReadError(err)
	}
	return statusObservation(t, target.Imported.FirstDue, s.client.cfg.Now())
}
func statusReadError(err error) error {
	if _, ok := err.(*issuesync.StatusError); ok {
		return err
	}
	if err == context.Canceled || err == context.DeadlineExceeded {
		return err
	}
	return blocked("TickTick status source is unavailable or outside the selected project")
}

// supersedesClose reports whether the pending close was for an earlier
// occurrence than the one just read. A cleared date does not show that the task
// advanced, so it keeps the close.
func (target StatusTarget) supersedesClose(task Task, raw string) (bool, error) {
	_, previous, _ := strings.Cut(target.Observed, "#")
	_, fresh, _ := strings.Cut(raw, "#")
	if fresh == previous || taskDue(task).IsZero() {
		return false, nil
	}
	// A staged checkpoint can precede the mapping write that makes the date visible.
	if (target.SourceUpdatedAt != nil && target.SourceUpdatedAt.Before(target.Imported.Version)) ||
		target.PendingAt.Before(target.ImportedAt) {
		return true, nil
	}
	hash, err := taskContentHash(task)
	if err != nil {
		return false, err
	}
	return hash != target.Imported.Hash, nil
}

func (s *clientSession) WriteStatus(ctx context.Context, target StatusTarget, desired string, admission func() error) (issuesync.StatusObservation, error) {
	var zero issuesync.StatusObservation
	if s.config.StatusSync != "two-way" || admission == nil || (desired != "open" && desired != "closed") {
		return zero, blocked("TickTick writes require two-way mode, valid status and admission")
	}
	if _, err := s.Project(ctx); err != nil {
		return zero, statusReadError(err)
	}
	task, err := s.readTask(ctx, target.ID)
	if err != nil {
		return zero, statusReadError(err)
	}
	obs, err := statusObservation(task, target.Imported.FirstDue, s.client.cfg.Now())
	if err != nil || obs.Status == desired {
		return obs, err
	}
	if desired == "open" {
		return zero, blocked("TickTick reopening is unsupported by the public status API; reopen the task in TickTick")
	}
	obs.Superseded, err = target.supersedesClose(task, *obs.RawStatus)
	if err != nil || obs.Superseded {
		return obs, err
	}
	if task.RepeatFlag != "" {
		return zero, blocked("TickTick recurring task completion requires manual action in TickTick")
	}
	if err = s.client.admit(ctx); err != nil {
		return zero, err
	}
	if err = admission(); err != nil {
		return zero, err
	}
	if ctx.Err() != nil {
		return zero, ctx.Err()
	}
	traced, sent := issuesync.TrackRequestWrite(ctx)
	req, err := http.NewRequestWithContext(traced, http.MethodPost, apiOrigin+s.path()+"/task/"+target.ID+"/complete", nil)
	if err != nil {
		return zero, blocked("invalid TickTick completion request")
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Accept", "application/json")
	res, err := s.client.http.Do(req)
	if err != nil {
		if !sent() {
			return zero, &issuesync.StatusError{Message: "TickTick completion could not connect"}
		}
		return zero, &issuesync.StatusError{Message: "TickTick completion response was lost", Ambiguous: true}
	}
	_ = res.Body.Close()
	var delay time.Duration
	if res.StatusCode == 429 || res.StatusCode >= 500 {
		delay = s.client.deferRequests(res.Header.Get("Retry-After"))
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return zero, &issuesync.StatusError{Message: fmt.Sprintf("TickTick completion failed (HTTP %d)", res.StatusCode), HTTPStatus: res.StatusCode, RetryAfter: delay, Ambiguous: res.StatusCode >= 500, Blocked: res.StatusCode >= 300 && res.StatusCode < 500 && res.StatusCode != 429 && res.StatusCode != 409}
	}
	obs, err = s.ReadStatus(ctx, target)
	if err != nil || obs.Status != desired {
		return zero, &issuesync.StatusError{Message: "TickTick completion could not be verified", Ambiguous: true}
	}
	return obs, nil
}
