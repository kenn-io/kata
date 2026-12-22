package roamsync

import (
	"context"
	"os"
	"strings"
	"time"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

// Adapter has no import or publication path. Only pending events drive reads.
type Adapter struct{ pin config.RoamResearchSyncConfig }

// NewAdapter uses the daemon-owned pin for every run.
func NewAdapter(pin config.RoamResearchSyncConfig) *Adapter { return &Adapter{pin: pin} }

// Provider identifies the bindings handled by this adapter.
func (*Adapter) Provider() string { return Provider }

// InitialPhase reports the only kind of work this adapter performs.
func (*Adapter) InitialPhase() string { return "status" }

// Prepare leaves the shared runner with an empty attributed batch.
func (*Adapter) Prepare(_ context.Context, b db.IssueSyncBinding, _ time.Time) (issuesync.Prepared, error) {
	return issuesync.Prepared{Binding: b, Batch: db.ImportBatchParams{Actor: "roam-research-sync"}}, nil
}

// OpenStatus validates the binding locally. A run with no pending changes
// never needs to contact Desktop.
func (a *Adapter) OpenStatus(_ context.Context, b db.IssueSyncBinding, _ time.Time) (issuesync.StatusRun, error) {
	pin, err := config.NormalizeRoamResearchSyncConfig(a.pin)
	if err != nil || !Destination(pin).Matches(b) {
		return nil, &issuesync.StatusError{Message: "Roam binding does not match the daemon's destination", Blocked: true}
	}
	token := strings.TrimSpace(os.Getenv(pin.TokenEnv))
	if token == "" {
		return nil, &issuesync.StatusError{Message: "Roam token is unavailable on the daemon", AuthFailure: true, RetryAfter: time.Minute}
	}
	return &statusRun{client: &client{target: Destination(pin), token: token}}, nil
}

type statusRun struct{ client *client }

type block struct {
	text        string
	marker      string
	observation issuesync.StatusObservation
}

func (r *statusRun) read(ctx context.Context, m db.IssueStatusMapping) (block, error) {
	uid := m.Mapping.ExternalID
	if err := ValidateUID(uid); err != nil {
		return block{}, &issuesync.StatusError{Message: err.Error(), Blocked: true}
	}
	text, at, err := r.client.read(ctx, uid)
	if err != nil {
		return block{}, err
	}
	if prior := m.State.Observed; prior != nil && !at.After(prior.Version) {
		at = prior.Version.Add(time.Millisecond)
	}
	for _, marker := range []string{"{{[[TODO]]}}", "{{[[DONE]]}}", "{{TODO}}", "{{DONE}}"} {
		if strings.HasPrefix(text, marker) {
			status := "open"
			if strings.Contains(marker, "DONE") {
				status = "closed"
			}
			return block{text, marker, issuesync.StatusObservation{RawStatus: &marker, Status: status, Version: at}}, nil
		}
	}
	return block{}, &issuesync.StatusError{Message: "Roam block " + uid + " has no leading TODO or DONE marker", Blocked: true}
}

func (r *statusRun) ReadStatus(ctx context.Context, m db.IssueStatusMapping) (issuesync.StatusObservation, error) {
	b, err := r.read(ctx, m)
	return b.observation, err
}

func (r *statusRun) WriteStatus(ctx context.Context, m db.IssueStatusMapping, desired string, admit func() error) (issuesync.StatusObservation, error) {
	b, err := r.read(ctx, m)
	if err != nil || b.observation.Status == desired {
		return b.observation, err
	}
	from, to := "TODO", "DONE"
	if desired == "open" {
		from, to = to, from
	}
	text := strings.Replace(b.marker, from, to, 1) + b.text[len(b.marker):]
	if err := r.client.update(ctx, m.Mapping.ExternalID, text, admit); err != nil {
		return issuesync.StatusObservation{}, err
	}
	verified, err := r.read(ctx, m)
	if err != nil || verified.text != text {
		return issuesync.StatusObservation{}, &issuesync.StatusError{Message: "Roam block update could not be verified", Ambiguous: true}
	}
	return verified.observation, nil
}
