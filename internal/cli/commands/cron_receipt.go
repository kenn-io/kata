package commands

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"time"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/uid"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

type cronReceiptWarning struct {
	Source  string `json:"source"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type cronReceiptPreview struct {
	Status   string                   `json:"status"`
	Basis    string                   `json:"basis,omitempty"`
	Delivery string                   `json:"delivery,omitempty"`
	Timezone string                   `json:"timezone,omitempty"`
	From     *time.Time               `json:"from,omitempty"`
	Next     []generated.ScheduleFire `json:"next"`
}

type cronReceipt struct {
	Version     int            `json:"receipt_version"`
	Action      string         `json:"action"`
	Persisted   jsontext.Value `json:"persisted"`
	Diagnostics struct {
		AsOf    time.Time          `json:"as_of"`
		Preview cronReceiptPreview `json:"preview"`
	} `json:"diagnostics"`
	Warnings []cronReceiptWarning `json:"warnings"`
}

// buildCronReceipt wraps a completed mutation response with an optional
// schedule preview from ValidateCronJob. Any preview failure degrades to
// status "unavailable" so a saved write never looks like a failed mutation.
func buildCronReceipt(ctx context.Context, client *kataclient.Client, projectID int64, action string, raw []byte, quiet bool) cronReceipt {
	r := cronReceipt{Version: 1, Action: action, Persisted: bytes.Clone(raw), Warnings: []cronReceiptWarning{}}
	r.Diagnostics.AsOf = time.Now().UTC()
	r.Diagnostics.Preview = cronReceiptPreview{Status: "skipped", Next: []generated.ScheduleFire{}}
	if quiet {
		return r
	}
	var saved struct {
		Job struct {
			UID                string         `json:"uid"`
			Name               string         `json:"name"`
			DefinitionEventUID string         `json:"definition_event_uid"`
			Definition         jsontext.Value `json:"definition"`
			DeletedAt          *time.Time     `json:"deleted_at"`
		} `json:"job"`
	}
	if err := json.Unmarshal(raw, &saved); err != nil || !uid.Valid(saved.Job.UID) || !uid.Valid(saved.Job.DefinitionEventUID) {
		r.Diagnostics.Preview.Status = "unavailable"
		r.Warnings = append(r.Warnings, cronReceiptWarning{Source: "receipt", Code: "response_unknown", Message: "Saved response retained; preview requires a recognized job identity and revision."})
		return r
	}
	job, err := cron.ParseJob(saved.Job.Definition)
	if err != nil {
		r.Diagnostics.Preview.Status = "unavailable"
		r.Warnings = append(r.Warnings, cronReceiptWarning{Source: "receipt", Code: "definition_unknown", Message: "Saved response retained; this client cannot interpret its job definition."})
		return r
	}
	if !job.Enabled || saved.Job.DeletedAt != nil {
		r.Warnings = append(r.Warnings, cronReceiptWarning{Source: "receipt", Code: "inactive", Message: "No upcoming dispatch is shown for a paused or deleted job."})
		return r
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	count := int64(3)
	from := r.Diagnostics.AsOf.Format(time.RFC3339Nano)
	res, err := client.ValidateCronJob(ctx, &generated.ValidateCronJobRequestOptions{
		PathParams: &generated.ValidateCronJobPath{ProjectID: projectID},
		Query:      &generated.ValidateCronJobQuery{Count: &count, From: &from},
		Body:       &generated.CronValidationBody{Name: &saved.Job.Name, Definition: []byte(saved.Job.Definition), UID: &saved.Job.UID, ExpectedEventUID: &saved.Job.DefinitionEventUID},
	})
	if err != nil {
		r.Diagnostics.Preview.Status = "unavailable"
		r.Warnings = append(r.Warnings, cronReceiptWarning{Source: "preview", Code: "unavailable", Message: "Job saved; schedule preview is unavailable."})
		return r
	}
	for _, e := range res.Errors {
		r.Warnings = append(r.Warnings, cronReceiptWarning{Source: "preview", Code: e.Code, Message: e.Stage + ": " + e.Message})
	}
	for _, w := range res.Warnings {
		r.Warnings = append(r.Warnings, cronReceiptWarning{Source: "preview", Code: w.Code, Message: w.Message})
		if w.Code == "parent_closed" || w.Code == "paused" {
			r.Diagnostics.Preview.Status = "skipped"
			return r
		}
	}
	s := res.Schedule
	native := cron.IsRecurringIssueJob(job)
	knownBasis := s != nil && (native && s.Delivery == "daemon" && s.Basis == "stored_progress" || !native && s.Delivery == "adapter" && s.Basis == "adapter_trigger")
	if !res.Valid || len(res.Errors) > 0 || !knownBasis {
		r.Diagnostics.Preview.Status = "unavailable"
		r.Warnings = append(r.Warnings, cronReceiptWarning{Source: "preview", Code: "unavailable", Message: "Job saved; schedule preview is unavailable."})
		return r
	}
	next := s.Next
	if next == nil {
		next = []generated.ScheduleFire{}
	}
	r.Diagnostics.Preview = cronReceiptPreview{Status: "available", Basis: s.Basis, Delivery: s.Delivery, Timezone: s.Zone, From: s.From, Next: next}
	return r
}
