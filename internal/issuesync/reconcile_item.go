package issuesync

import "go.kenn.io/kata/internal/db"

// LocalReconcileItem rebuilds an import item from an imported issue's current
// local fields. Providers use it to reconcile relationships for a mapped issue
// whose content the run must not import, such as one outside a cutoff. The
// caller adds links and LinkTypesAuthoritative.
func LocalReconcileItem(issue db.Issue, externalID string) db.ImportItem {
	item := db.ImportItem{
		ExternalID: externalID,
		Title:      issue.Title,
		Body:       issue.Body,
		Author:     issue.Author,
		Owner:      issue.Owner,
		Status:     issue.Status,
		CreatedAt:  issue.CreatedAt,
		UpdatedAt:  issue.UpdatedAt,
		ClosedAt:   issue.ClosedAt,
	}
	if issue.ClosedReason != nil {
		reason := *issue.ClosedReason
		item.ClosedReason = &reason
	}
	return item
}
