package gitlabsync

import (
	"fmt"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/importlabels"
)

// BuildImportBatch maps GitLab issues, their user notes, and hierarchy reads to
// kata import items. System notes and internal notes are never imported.
func BuildImportBatch(sourceKey string, cfg Config, issues []Issue, notes map[int][]Note, parents ParentData, syncStartedAt time.Time) db.ImportBatchParams {
	batch := db.ImportBatchParams{
		Source:                      sourceKey,
		Actor:                       actorGitLab,
		SourceOwnsContent:           true,
		ReconcileLabelsForUnchanged: map[string][]string{},
		Items:                       make([]db.ImportItem, 0, len(issues)),
	}
	prefix := cfg.UseTitlePrefix()
	for _, issue := range issues {
		if issue.Moved() {
			continue
		}
		createdAt, updatedAt := normalizedTimes(issue, syncStartedAt)
		body := issueDescription(issue)
		item := db.ImportItem{
			ExternalID:  IssueExternalID(issue.ID),
			Title:       issueTitle(issue, prefix),
			SourceTitle: new(strings.TrimSpace(issue.Title)),
			SourceBody:  &body,
			Body:        body + "\n---\nImported from GitLab: " + strings.TrimSpace(issue.WebURL),
			Author:      username(issue.Author),
			Owner:       firstAssignee(issue.Assignees),
			Status:      issueStatus(issue),
			CreatedAt:   createdAt,
			UpdatedAt:   updatedAt,
			Comments:    importNotes(notes[issue.IID], updatedAt, syncStartedAt),
		}
		seen := map[string]struct{}{}
		item.Labels = importlabels.AppendNormalized(nil, seen, issue.Labels...)
		if !prefix {
			item.Labels = importlabels.AppendNormalized(item.Labels, seen, "GitLab")
		}
		if item.Status == "closed" {
			reason := "done"
			item.ClosedReason = &reason
			closedAt := timeValue(issue.ClosedAt)
			if closedAt.IsZero() || closedAt.Before(createdAt) {
				closedAt = updatedAt
				item.ClosedAtFromEdit = true
			}
			item.ClosedAt = &closedAt
		}
		switch parents.Scan {
		case ParentScanUnsupported:
			item.LinkTypesAuthoritative = map[string]bool{"parent": false}
		case ParentScanComplete:
			item.LinkTypesAuthoritative = map[string]bool{"parent": parents.Authoritative(issue.IID)}
			if id, ok := parents.ParentOf[issue.IID]; ok && parents.Authoritative(issue.IID) {
				item.Links = append(item.Links, db.ImportLink{Type: "parent", TargetExternalID: IssueExternalID(id)})
			}
		case ParentScanAbsent:
			item.LinkTypesAuthoritative = map[string]bool{"parent": false}
		}
		batch.ReconcileLabelsForUnchanged[item.ExternalID] = []string{"gitlab"}
		batch.Items = append(batch.Items, item)
	}
	return batch
}

// IssueExternalID is the canonical import key: the GitLab global issue ID,
// which equals the work item ID and survives project renames and transfers.
func IssueExternalID(id int64) string { return fmt.Sprintf("issue-id:%d", id) }

// NoteExternalID is the canonical import key for an issue note.
func NoteExternalID(id int64) string { return fmt.Sprintf("note-id:%d", id) }

// MovedCommentExternalID is the canonical import key for the notice recorded
// when an already-imported GitLab issue is moved to another project.
func MovedCommentExternalID(issueID, movedToID int64) string {
	return fmt.Sprintf("moved:%d:%d", issueID, movedToID)
}

func issueTitle(issue Issue, prefix bool) string {
	title := strings.TrimSpace(issue.Title)
	if prefix {
		if title == "" {
			title = "(untitled)"
		}
		return fmt.Sprintf("[GitLab #%d] %s", issue.IID, title)
	}
	if title == "" {
		return fmt.Sprintf("(untitled GitLab issue #%d)", issue.IID)
	}
	return issue.Title
}

func issueDescription(issue Issue) string {
	body := ""
	if issue.Description != nil {
		body = strings.TrimRight(*issue.Description, "\n")
	}
	return body
}

func username(u *User) string {
	if u == nil || strings.TrimSpace(u.Username) == "" {
		return gitlabGhost
	}
	return strings.TrimSpace(u.Username)
}

func firstAssignee(users []User) *string {
	if len(users) == 0 || strings.TrimSpace(users[0].Username) == "" {
		return nil
	}
	return new(strings.TrimSpace(users[0].Username))
}

func issueStatus(issue Issue) string {
	if strings.EqualFold(strings.TrimSpace(issue.State), "closed") {
		return "closed"
	}
	return "open"
}

func timeValue(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.UTC()
}

func normalizedTimes(issue Issue, syncStartedAt time.Time) (time.Time, time.Time) {
	createdAt, updatedAt := timeValue(issue.CreatedAt), timeValue(issue.UpdatedAt)
	if createdAt.IsZero() {
		createdAt = updatedAt
	}
	if updatedAt.IsZero() {
		updatedAt = createdAt
	}
	if createdAt.IsZero() {
		createdAt, updatedAt = syncStartedAt, syncStartedAt
	}
	if updatedAt.Before(createdAt) {
		updatedAt = createdAt
	}
	return createdAt, updatedAt
}

func importNotes(notes []Note, issueUpdatedAt, syncStartedAt time.Time) []db.ImportComment {
	out := make([]db.ImportComment, 0, len(notes))
	for _, note := range notes {
		if note.System || note.Internal || note.ID <= 0 {
			continue
		}
		body := note.Body
		if strings.TrimSpace(body) == "" {
			body = "(no content)"
		}
		createdAt := timeValue(note.CreatedAt)
		if createdAt.IsZero() {
			createdAt = issueUpdatedAt
		}
		if createdAt.IsZero() {
			createdAt = syncStartedAt
		}
		out = append(out, db.ImportComment{ExternalID: NoteExternalID(note.ID), Author: username(note.Author), Body: body, CreatedAt: createdAt})
	}
	return out
}
