package main

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
	gitcmd "go.kenn.io/kit/git/cmd"
	gitrepo "go.kenn.io/kit/git/repo"
)

type auditGitDrift struct {
	Evidence string `json:"evidence"`
	Status   string `json:"status"`
}

type auditGitDriftGroup struct {
	Issue string          `json:"issue"`
	Items []auditGitDrift `json:"items"`
}

func verifyAuditGit(ctx context.Context, cmd *cobra.Command, client *kataclient.Client, pid int64, dir, requested string, bs []byte) error {
	root, err := gitrepo.Root(ctx, dir)
	if err != nil {
		return err
	}
	dir = root
	base, err := resolveAuditGitBase(ctx, dir, requested)
	if err != nil {
		return err
	}
	var response generated.AuditClosesResponseBody
	if err := json.Unmarshal(bs, &response); err != nil {
		return err
	}
	history, err := auditGitHistory(ctx, client, pid, response.Rows)
	if err != nil {
		return err
	}
	groups := make([]auditGitDriftGroup, 0)
	indexes := make(map[string]int)
	count := 0
	for _, row := range response.Rows {
		if !auditGitRelevant(row) {
			continue
		}
		var items []auditGitDrift
		if event, ok := history[row.EventID]; ok {
			items, err = auditGitCloseEvents(ctx, &generated.PollEventsBody{Events: []generated.EventEnvelope{event}}, row.EventID, row.Issue, dir, base)
		} else {
			items, err = auditGitClose(ctx, client, pid, row.EventID, row.Issue, dir, base)
		}
		if err != nil {
			return err
		}
		if len(items) == 0 {
			continue
		}
		index, ok := indexes[row.Issue]
		if !ok {
			index = len(groups)
			indexes[row.Issue] = index
			groups = append(groups, auditGitDriftGroup{Issue: row.Issue})
		}
		groups[index].Items = append(groups[index].Items, items...)
		count += len(items)
	}
	if err := printAuditDrift(cmd, groups, count); err != nil {
		return err
	}
	if count != 0 {
		return auditDriftFailure(groups, count)
	}
	return nil
}

func auditGitRelevant(row generated.AuditCloseRow) bool {
	return slices.Contains(row.EvidenceTypes, string(api.EvidenceCommit)) || slices.Contains(row.EvidenceTypes, string(api.EvidenceReviewedPaths))
}

// A bounded ID span also bounds the number of events the server can return,
// including unrelated events interleaved with the requested closes.
func auditGitHistory(ctx context.Context, client *kataclient.Client, pid int64, rows []generated.AuditCloseRow) (map[int64]generated.EventEnvelope, error) {
	const batchSpan int64 = 100
	var ids []int64
	for _, row := range rows {
		if auditGitRelevant(row) {
			ids = append(ids, row.EventID)
		}
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	history := make(map[int64]generated.EventEnvelope, len(ids))
	for start := 0; start < len(ids); {
		end := start + 1
		for end < len(ids) && ids[end]-ids[start] < batchSpan {
			end++
		}
		limit := ids[end-1] - ids[start] + 1
		events, err := client.PollProjectEvents(ctx, &generated.PollProjectEventsRequestOptions{
			PathParams: &generated.PollProjectEventsPath{ProjectID: pid},
			Query:      &generated.PollProjectEventsQuery{AfterID: new(ids[start] - 1), Limit: &limit},
		})
		if err != nil {
			return nil, err
		}
		if !events.ResetRequired {
			for _, event := range events.Events {
				if _, ok := slices.BinarySearch(ids[start:end], event.EventID); ok {
					history[event.EventID] = event
				}
			}
		}
		start = end
	}
	return history, nil
}

type auditAgentDrift struct{ groups []auditGitDriftGroup }

func (*auditAgentDrift) Error() string { return "audit drift detected" }

func auditDriftFailure(groups []auditGitDriftGroup, count int) error {
	err := &cliError{Kind: kindChecksFailed, ExitCode: 1, Message: "audit drift detected"}
	if currentOutputMode() == outputAgent {
		err.Message = fmt.Sprintf("count=%d", count)
		err.cause = &auditAgentDrift{groups: groups}
	}
	return err
}

func printAuditAgentRows(out io.Writer, groups []auditGitDriftGroup) error {
	for _, issue := range groups {
		for _, item := range issue.Items {
			if err := writeAgentKVRow(out, agentRowField("issue", issue.Issue), agentRowField("evidence", item.Evidence), agentRowField("status", item.Status)); err != nil {
				return err
			}
		}
	}
	return nil
}

// Pin the base once so a checkout or fetch cannot change the comparison mid-report.
func resolveAuditGitBase(ctx context.Context, dir, ref string) (string, error) {
	git := gitcmd.New()
	if ref == "" {
		base, err := auditGitObject(ctx, dir, "refs/remotes/origin/HEAD^{commit}")
		if err != nil {
			return "", err
		}
		if base != "" {
			return base, nil
		}
		ref = "HEAD"
	}
	out, err := git.Output(ctx, dir, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve Git --base %q: %w", ref, err)
	}
	return strings.TrimSpace(string(out)), nil
}

func auditGitClose(ctx context.Context, client *kataclient.Client, pid, eventID int64, issue, dir, base string) ([]auditGitDrift, error) {
	// The audit row names the historical close, even after an issue reopens.
	events, err := client.PollProjectEvents(ctx, &generated.PollProjectEventsRequestOptions{
		PathParams: &generated.PollProjectEventsPath{ProjectID: pid},
		Query:      &generated.PollProjectEventsQuery{AfterID: new(eventID - 1), Limit: new(int64(1))},
	})
	if err != nil {
		return nil, err
	}
	if events.ResetRequired {
		events, err = auditGitIssueHistory(ctx, client, pid, eventID, issue)
		if err != nil {
			return nil, err
		}
	}
	return auditGitCloseEvents(ctx, events, eventID, issue, dir, base)
}

func auditGitIssueHistory(ctx context.Context, client *kataclient.Client, pid, eventID int64, issue string) (*generated.PollEventsBody, error) {
	events, err := client.PollProjectEvents(ctx, &generated.PollProjectEventsRequestOptions{
		PathParams: &generated.PollProjectEventsPath{ProjectID: pid},
		Query:      &generated.PollProjectEventsQuery{Issue: &issue, AfterID: new(eventID - 1), Limit: new(int64(1))},
	})
	if err != nil {
		if status := kataclient.StatusCode(err); status == http.StatusNotFound || status == http.StatusForbidden {
			return &generated.PollEventsBody{}, nil
		}
		return nil, err
	}
	return events, nil
}

func auditGitCloseEvents(ctx context.Context, events *generated.PollEventsBody, eventID int64, issue, dir, base string) ([]auditGitDrift, error) {
	evidence, err := auditCloseEvidence(events, eventID)
	if err != nil || len(evidence) == 0 {
		return []auditGitDrift{{"close event", "history unavailable"}}, nil
	}
	var items []auditGitDrift
	for _, e := range evidence {
		switch api.EvidenceType(e.Type) {
		case api.EvidenceCommit:
			sha := strings.TrimSpace(e.SHA)
			if !gitrepo.LooksLikeSHA(sha) {
				items = append(items, auditGitDrift{sha, "unknown commit"})
				continue
			}
			commit, err := auditGitObject(ctx, dir, sha+"^{commit}")
			if err != nil {
				return nil, fmt.Errorf("issue %q evidence %q: %w", issue, sha, err)
			}
			if !strings.HasPrefix(commit, strings.ToLower(sha)) {
				items = append(items, auditGitDrift{sha, "unknown commit"})
				continue
			}
			reachable, err := gitrepo.IsAncestor(ctx, dir, commit, base)
			if err != nil {
				return nil, fmt.Errorf("issue %q evidence %q: check ancestry: %w", issue, sha, err)
			}
			if !reachable {
				items = append(items, auditGitDrift{sha, "unreachable"})
			}
		case api.EvidenceReviewedPaths:
			for _, p := range e.Paths {
				s := filepath.ToSlash(p)
				if filepath.IsAbs(s) || strings.Contains(s, "\x00") || slices.Contains(strings.Split(s, "/"), "..") {
					items = append(items, auditGitDrift{p, "missing path"})
					continue
				}
				if s = path.Clean(s); s == "." {
					s = "./"
				}
				object, err := auditGitObject(ctx, dir, base+":"+s)
				if err != nil {
					return nil, fmt.Errorf("issue %q evidence %q: %w", issue, p, err)
				}
				if object == "" {
					items = append(items, auditGitDrift{p, "missing path"})
				}
			}
		}
	}
	return items, nil
}

func auditCloseEvidence(events *generated.PollEventsBody, eventID int64) ([]db.Evidence, error) {
	if events.ResetRequired {
		return nil, nil
	}
	for _, event := range events.Events {
		if event.EventID == eventID {
			return effectiveCloseEvidence([]generated.EventEnvelope{event}, event.EventUID)
		}
	}
	return nil, nil
}

func auditGitObject(ctx context.Context, dir, ref string) (string, error) {
	out, err := gitcmd.New().Output(ctx, dir, "rev-parse", "--quiet", "--verify", "--end-of-options", ref)
	if gitcmd.IsExitCode(err, 1) {
		return "", nil
	}
	return strings.TrimSpace(string(out)), err
}

func printAuditDrift(cmd *cobra.Command, grouped []auditGitDriftGroup, count int) error {
	mode := currentOutputMode()
	out := cmd.OutOrStdout()
	if mode == outputJSON {
		return emitJSON(out, struct {
			Drift []auditGitDriftGroup `json:"drift"`
		}{grouped})
	}
	if mode == outputAgent {
		if count == 0 {
			_, err := fmt.Fprintln(out, "OK audit_drift count=0")
			return err
		}
		return nil
	} else if count == 0 {
		_, err := fmt.Fprintln(out, "No drift detected")
		return err
	}
	for _, issue := range grouped {
		if _, err := fmt.Fprintln(out, issue.Issue); err != nil {
			return err
		}
		for _, item := range issue.Items {
			if _, err := fmt.Fprintf(out, "  evidence %s: %s\n", textsafe.Line(item.Evidence), item.Status); err != nil {
				return err
			}
		}
	}
	return nil
}
