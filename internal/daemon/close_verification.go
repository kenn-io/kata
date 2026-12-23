package daemon

import (
	"context"
	"fmt"
	"slices"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/commentref"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/shellquote"
)

func projectNameForRecords(records []commentref.Record, issueUID string) string {
	for _, r := range records {
		if r.IssueUID == issueUID {
			return r.ProjectName
		}
	}
	return ""
}

// checkCloseVerification validates explicit confirmed/refuted evidence against
// the issue's authorized comment graph, normalizes cited comments to canonical
// comment UIDs, and enforces verify.required=true on done closes. When verdict
// citations are evaluated, it returns the pre-read event fence ID so closure
// rejects concurrent comment or lifecycle mutations atomically.
func checkCloseVerification(ctx context.Context, cfg ServerConfig, issue db.Issue, body api.CloseActionRequestBody, evidence []db.Evidence) (*int64, error) {
	hasCitation := slices.ContainsFunc(body.Evidence, func(e api.Evidence) bool {
		return e.Type == api.EvidenceConfirmed || e.Type == api.EvidenceRefuted
	})
	required := db.VerificationRequired(issue)
	if !hasCitation && (body.Reason != "done" || !required) {
		return nil, nil
	}
	var fenceID *int64
	if hasCitation {
		fence, err := db.CloseVerificationFence(ctx, cfg.DB, issue.ProjectID)
		if err != nil {
			return nil, internalAPIError(err)
		}
		fenceID = &fence
	}

	records, err := readCommentRecords(ctx, cfg.DB, db.CommentGraphQuery{
		ProjectID:       issue.ProjectID,
		SelectedIssueID: issue.ID,
		VerdictClosure:  true,
	})
	if err != nil {
		return nil, err
	}
	v := commentref.Evaluate(records, issue.UID)
	projectName := projectNameForRecords(records, issue.UID)

	citedConfirmed := false
	for index, e := range body.Evidence {
		if e.Type != api.EvidenceConfirmed && e.Type != api.EvidenceRefuted {
			continue
		}
		citedConfirmed = citedConfirmed || e.Type == api.EvidenceConfirmed
		claim, err := commentref.Resolve(records, issue.UID, e.Comment, projectName)
		if err != nil {
			return nil, api.NewError(400, "validation", fmt.Sprintf("%s comment %q is not a live comment on this issue", e.Type, e.Comment), "", nil)
		}
		recordCommentResponseScope(ctx, records, []commentref.Record{claim})
		if claim.IssueUID != issue.UID {
			return nil, api.NewError(400, "validation", fmt.Sprintf("%s comment %q is not a live comment on this issue", e.Type, e.Comment), "", nil)
		}
		if claim.ReplyKind == "confirm" || claim.ReplyKind == "refute" || claim.OriginalReplyKind == "confirm" || claim.OriginalReplyKind == "refute" {
			return nil, api.NewError(400, "validation", "verdict evidence must cite the claim, not its confirm/refute reply", "", nil)
		}
		handle := commentref.HandleForIssue(claim.Handle, claim.IssueUID, claim.IssueShortID, issue.UID)
		evidence[index].Comment = claim.UID
		verdict := v.Claims[handle]
		var detail string
		switch {
		case !verdict.Eligible:
			detail = fmt.Sprintf("%s is superseded or is a verdict reply; cite a live claim", handle)
		case len(verdict.Confirmations) > 0 && len(verdict.OpenRefutations) > 0:
			detail = fmt.Sprintf("%s is contested: confirmed by %s, refuted by %s (open refutation)", handle, verdict.Confirmations[0], verdict.OpenRefutations[0])
		case e.Type == api.EvidenceConfirmed && len(verdict.OpenRefutations) > 0:
			detail = fmt.Sprintf("%s has an open refutation %s", handle, verdict.OpenRefutations[0])
		case e.Type == api.EvidenceConfirmed && len(verdict.Confirmations) == 0:
			if verdict.HasStaleConfirmation {
				detail = fmt.Sprintf("%s has no qualifying confirmation newer than the claim's last edit. Editing an old one does not count. "+
					"Ask the reviewer to recheck the claim and post a new confirmation, under their own teammate name if they share the author's account: "+
					"kata comment %s --confirm %s -m \"<what you rechecked>\". Add --force if they already confirmed it.", handle, shellquote.Quote(qualifiedID(projectName, issue.ShortID)), handle)
			} else {
				detail = missingVerdictEvidence(handle, "confirmation")
			}
		case e.Type == api.EvidenceRefuted && len(verdict.Confirmations) > 0:
			detail = fmt.Sprintf("%s has a counting confirmation; refuted evidence requires none", handle)
		case e.Type == api.EvidenceRefuted && len(verdict.IndependentRefutations) == 0:
			detail = missingVerdictEvidence(handle, "open refutation")
		}
		if detail != "" {
			return nil, api.NewError(400, "validation", detail, "", nil)
		}
	}

	if body.Reason == "done" && required && !citedConfirmed {
		return nil, api.NewError(409, "confirmation_required",
			"verify.required=true requires confirmed evidence citing a claim verified by another teammate or author",
			fmt.Sprintf("Post a claim comment on %s, ask another teammate or author to confirm it, then close --done with --confirmed c:<claim>.", issue.ShortID),
			nil)
	}
	return fenceID, nil
}

func missingVerdictEvidence(handle, kind string) string {
	return fmt.Sprintf("%s has no %s from another teammate or author that qualifies as evidence. "+
		"The reply needs at least %d characters after whitespace normalization.", handle, kind, db.MinVerdictBodyRunes)
}
