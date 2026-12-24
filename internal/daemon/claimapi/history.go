package claimapi

import (
	"context"
	"errors"
	"net/http"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

// ResolveHistoryIssue applies the same access rules to polling and close audits.
func ResolveHistoryIssue(ctx context.Context, cfg httpd.Config, projectID int64, ref, caller string) (db.Issue, error) {
	// Hide deleted subjects at lookup time under host access so even an
	// error resolving their current project cannot reveal them.
	include := db.IncludeDeletedYes
	if httpd.HostAccessGoverns(ctx) {
		include = db.IncludeDeletedNo
	}
	issue, err := httpd.ActiveIssueByRef(ctx, cfg.DB, projectID, ref, include)
	if err != nil {
		return db.Issue{}, err
	}
	if issue.DeletedAt != nil {
		if err := requireDeletedHistoryAccess(ctx, cfg, projectID, issue, caller); err != nil {
			return db.Issue{}, err
		}
	}
	return issue, nil
}

// requireDeletedHistoryAccess lets a soft-deleted issue's history be read by
// whoever the restore action would accept: the same attributed-actor and claim
// checks restore runs, with requestActor standing in for restore's body actor.
// An insecure-readonly caller is anonymous, and restore refuses it before any
// handler runs, so it is refused here too. Under a host access controller the
// caller never reaches this function: its restore decisions carry transaction
// fences this read cannot honor, so the handler resolves with deleted issues
// excluded and deleted history answers issue_not_found as it did before this
// feature. Every refusal (an API error below 500 other than a hub
// error) answers issue_not_found; hub rate limits and errors keep their status.
func requireDeletedHistoryAccess(ctx context.Context, cfg httpd.Config, projectID int64, issue db.Issue, requestActor string) error {
	notFound := api.NewError(404, "issue_not_found", "issue not found", "", nil)
	if httpd.InsecureReadonlyRequest(ctx) {
		return notFound
	}
	actor, err := httpd.AttributedActor(ctx, requestActor)
	if err != nil {
		return notFound
	}
	err = RequireFederatedIssueClaim(ctx, cfg, projectID, issue, actor)
	return refuseDeletedHistory(err, notFound)
}

// refuseDeletedHistory maps an API error below 500 (other than a hub error) to
// notFound and passes every other error, including nil, through.
func refuseDeletedHistory(err, notFound error) error {
	var apiErr *api.APIError
	if errors.As(err, &apiErr) && apiErr.Status < http.StatusInternalServerError && apiErr.Status != http.StatusTooManyRequests &&
		apiErr.Code != "hub_claim_failed" {
		return notFound
	}
	return err
}
