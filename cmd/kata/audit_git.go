package main

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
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
	groups := make([]auditGitDriftGroup, 0)
	indexes := make(map[string]int)
	count := 0
	for _, row := range response.Rows {
		if !slices.Contains(row.EvidenceTypes, string(api.EvidenceCommit)) && !slices.Contains(row.EvidenceTypes, string(api.EvidenceReviewedPaths)) {
			continue
		}
		items, err := auditGitClose(ctx, client, pid, row.EventID, row.Issue, dir, base)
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
		return &cliError{Kind: kindChecksFailed, ExitCode: 1, Message: "audit drift detected"}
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
		events, err = client.PollProjectEvents(ctx, &generated.PollProjectEventsRequestOptions{
			PathParams: &generated.PollProjectEventsPath{ProjectID: pid},
			Query:      &generated.PollProjectEventsQuery{Issue: &issue, AfterID: new(eventID - 1), Limit: new(int64(1))},
		})
		if err != nil {
			if status := kataclient.StatusCode(err); status == http.StatusNotFound || status == http.StatusForbidden {
				return []auditGitDrift{{"close event", "history unavailable"}}, nil
			}
			return nil, err
		}
	}
	evidence, err := auditCloseEvidence(events, eventID)
	if err != nil {
		return []auditGitDrift{{"close event", "history unavailable"}}, nil
	}
	if len(evidence) == 0 {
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
				return nil, err
			}
			if !strings.HasPrefix(commit, strings.ToLower(sha)) {
				items = append(items, auditGitDrift{sha, "unknown commit"})
				continue
			}
			reachable, err := gitrepo.IsAncestor(ctx, dir, commit, base)
			if err != nil {
				return nil, err
			}
			if !reachable {
				items = append(items, auditGitDrift{sha, "unreachable"})
			}
		case api.EvidenceReviewedPaths:
			for _, p := range e.Paths {
				if p == "." || p == "./" {
					continue
				}
				if filepath.IsAbs(p) || strings.Contains(p, "\x00") || slices.Contains(strings.Split(p, "/"), "..") || strings.Contains(p, "//") {
					items = append(items, auditGitDrift{p, "missing path"})
					continue
				}
				object, err := auditGitObject(ctx, dir, base+":"+p)
				if err != nil {
					return nil, err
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
	if events.ResetRequired || len(events.Events) == 0 || events.Events[0].EventID != eventID {
		return nil, nil
	}
	return effectiveCloseEvidence(events.Events, events.Events[0].EventUID)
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
		if _, err := fmt.Fprintf(out, "OK audit_drift count=%d\n", count); err != nil {
			return err
		}
	} else if count == 0 {
		_, err := fmt.Fprintln(out, "No drift detected")
		return err
	}
	for _, issue := range grouped {
		if mode != outputAgent {
			if _, err := fmt.Fprintln(out, issue.Issue); err != nil {
				return err
			}
		}
		for _, item := range issue.Items {
			if mode == outputAgent {
				if err := writeAgentKVRow(out,
					agentRowField("issue", issue.Issue),
					agentRowField("evidence", item.Evidence),
					agentRowField("status", item.Status),
				); err != nil {
					return err
				}
			} else if _, err := fmt.Fprintf(out, "  evidence %s: %s\n", textsafe.Line(item.Evidence), item.Status); err != nil {
				return err
			}
		}
	}
	return nil
}
