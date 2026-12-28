package issuecmd

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// optionalCloseEvidenceForShow leaves ordinary issue display available when
// scoped history is unsupported or the host does not grant history access.
func optionalCloseEvidenceForShow(ctx context.Context, hc *http.Client, base string, pid int64, ref string) ([]db.Evidence, error) {
	if err := cli.RequireDaemonAPIVersion(ctx, hc, base, cli.APIVersionEffectiveCloseEventUID, "attachment close evidence in issue history"); err != nil {
		return nil, nil
	}
	evidence, err := closeEvidenceForShow(ctx, hc, base, pid, ref)
	var cliErr *cli.Error
	if errors.As(err, &cliErr) && (cliErr.HTTPStatus == http.StatusForbidden || cliErr.HTTPStatus == http.StatusNotFound) {
		return nil, nil
	}
	return evidence, err
}

// closeEvidenceForShow reads subject history only for human/agent output.
// The JSON show response remains the daemon's unmodified show payload.
func closeEvidenceForShow(ctx context.Context, hc *http.Client, base string, pid int64, ref string) ([]db.Evidence, error) {
	client, err := kataclient.NewWithHTTPClient(base, hc)
	if err != nil {
		return nil, err
	}
	var events []generated.EventEnvelope
	var effectiveCloseEventUID string
	var after int64
	const limit = int64(1000)
	for {
		query := &generated.PollProjectEventsQuery{Issue: &ref, AfterID: &after, Limit: new(limit)}
		if after == 0 {
			query.IncludeEffectiveCloseEventUID = new(true)
		}
		response, err := client.PollProjectEventsWithResponse(ctx, &generated.PollProjectEventsRequestOptions{PathParams: &generated.PollProjectEventsPath{ProjectID: pid}, Query: query})
		if response == nil {
			return nil, cli.ExternalCLITransportError(response, err)
		}
		if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, err); err != nil {
			return nil, err
		}

		if response.Headers200 == nil || response.Headers200.XKataEventsIssueUID != ref {
			return nil, fmt.Errorf("history does not match issue %s", ref)
		}
		var page generated.PollEventsBody
		if err := json.Unmarshal(response.Body, &page); err != nil {
			return nil, err
		}
		if page.ResetRequired {
			return nil, errors.New("could not load issue history; retry")
		}
		if after == 0 {
			if page.EffectiveCloseEventUID != nil {
				effectiveCloseEventUID = *page.EffectiveCloseEventUID
			}
			if effectiveCloseEventUID == "" {
				return nil, nil
			}
		}
		for _, event := range page.Events {
			switch event.Type {
			case "issue.closed", "issue.reopened", "issue.updated", db.RepeatedImportEventType, "issue.created", "issue.snapshot":
				if event.IssueUID == nil || *event.IssueUID != ref {
					return nil, errors.New("history includes another issue's events")
				}
				events = append(events, event)
			}
		}
		if len(page.Events) < int(limit) {
			return effectiveCloseEvidence(events, effectiveCloseEventUID)
		}
		if page.NextAfterID <= after {
			return nil, errors.New("could not load more issue history")
		}
		after = page.NextAfterID
	}
}

func effectiveCloseEvidence(events []generated.EventEnvelope, effectiveCloseEventUID string) ([]db.Evidence, error) {
	for _, event := range events {
		if event.EventUID != effectiveCloseEventUID {
			continue
		}
		if event.Type != "issue.closed" {
			return nil, errors.New("invalid close history")
		}
		var payload struct {
			Evidence []db.Evidence `json:"evidence"`
		}
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			return nil, fmt.Errorf("decode close history: %w", err)
		}
		return payload.Evidence, nil
	}
	return nil, errors.New("close history is incomplete")
}

func printShowAttachmentEvidence(out io.Writer, b showResponseForCLI) error {
	fileIndex := 0
	for _, e := range b.CloseEvidence {
		if e.Type == "file" && e.File != nil {
			label := fmt.Sprintf("file[%d] %s:%s", fileIndex, e.File.Source, e.File.Path)
			fileIndex++
			if e.File.SHA256 != "" {
				label += " sha256:" + e.File.SHA256
			} else {
				label += " (unverified)"
			}
			if _, err := fmt.Fprintln(out, "Evidence: "+textsafe.Line(label)); err != nil {
				return err
			}
			continue
		}
		if e.Type != "attachment" {
			continue
		}
		current, live := metadata.Valid(b.Issue.Metadata[metadata.AttachmentPrefix+e.AttachmentID])
		descriptor := e.Attachment
		if descriptor == nil && live {
			descriptor = &current
		}
		label := "attachment " + e.AttachmentID + " (removed)"
		if descriptor != nil {
			encoded, err := json.Marshal(descriptor)
			if err != nil {
				return err
			}
			frozen, valid := metadata.Valid(encoded)
			if valid {
				state := ""
				if !live {
					state = " (removed)"
				} else if current.DocbankVersion != frozen.DocbankVersion ||
					current.Origin != frozen.Origin {
					state = " (changed)"
				}
				label = fmt.Sprintf("attachment %s: %s · %d bytes%s", e.AttachmentID, frozen.Name, frozen.Size, state)
			} else {
				label = "Invalid attachment details: " + e.AttachmentID
			}
		}
		if _, err := fmt.Fprintln(out, "Evidence: "+textsafe.Line(label)); err != nil {
			return err
		}
	}
	return nil
}
