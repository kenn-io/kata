package httpd

import (
	"context"
	"errors"
	"slices"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/commentref"
	"go.kenn.io/kata/internal/db"
)

// CommentReferenceError maps a comment reference failure to an API error.
func CommentReferenceError(err error) error {
	if errors.Is(err, commentref.ErrNotFound) {
		return api.NewError(404, "comment_not_found", "comment not found", "", nil)
	}
	if errors.Is(err, commentref.ErrAmbiguous) {
		return api.NewError(409, "ambiguous_comment", err.Error(), "use a longer suffix or the full comment UID", nil)
	}
	return api.NewError(400, "validation", err.Error(), "", nil)
}
func graphRecord(r db.CommentGraphRecord) commentref.Record {
	return commentref.Record{
		Comment:           r.Comment,
		OriginalReplyKind: r.OriginalReplyKind,
		IssueUID:          r.IssueUID,
		IssueShortID:      r.IssueShortID,
		ProjectUID:        r.ProjectUID,
		ProjectID:         r.ProjectID,
		ProjectName:       r.ProjectName,
	}
}

// AuthorizeCommentEndpoint authorizes the other end of a comment reply.
// Endpoint authorization uses an isolated host decision so an invisible moved
// target cannot contaminate authorization of the source or another target.
func AuthorizeCommentEndpoint(ctx context.Context, projectID int64) error {
	if state, ok := ctx.Value(HostAccessStateContextKey{}).(*HostAccessState); ok {
		isolated := *state
		isolated.Request.Operation.ProjectIDs = slices.Clone(state.Request.Operation.ProjectIDs)
		isolated.Request.Operation.ProjectUIDs = slices.Clone(state.Request.Operation.ProjectUIDs)
		ctx = context.WithValue(ctx, HostAccessStateContextKey{}, &isolated)
	}
	_, err := AuthorizeHostProjectScope(ctx, []int64{projectID}, nil, false)
	return err
}

// ProjectCommentGraph resolves the reply links in data to records the caller
// may see.
func ProjectCommentGraph(ctx context.Context, data db.CommentGraphData) ([]commentref.Record, error) {
	handles := make(map[int64]map[string]string, len(data.CommentUIDsByProject))
	for projectID, uids := range data.CommentUIDsByProject {
		handles[projectID] = commentref.Handles(uids)
	}
	records := make([]commentref.Record, 0, len(data.Comments))
	for _, r := range data.Comments {
		record := graphRecord(r)
		if suffix := handles[r.ProjectID][record.UID]; suffix != "" {
			record.Handle = "c:" + suffix
		}
		records = append(records, record)
	}
	states := map[string]commentref.TargetState{}
	for id, state := range data.Targets {
		projected := commentref.TargetState{Status: state.Status}
		projectID := state.ProjectID
		if state.Record != nil {
			projectID = state.Record.ProjectID
		}
		if projectID != 0 {
			if err := AuthorizeCommentEndpoint(ctx, projectID); err != nil {
				var apiErr *api.APIError
				if errors.As(err, &apiErr) && apiErr.Status == 404 {
					projected.Status = "hidden"
					states[id] = projected
					continue
				}
				return nil, err
			}
		}
		if state.Record != nil {
			r := graphRecord(*state.Record)
			if suffix := handles[r.ProjectID][r.UID]; suffix != "" {
				r.Handle = "c:" + suffix
			}
			projected.Target = &r
		}
		states[id] = projected
	}
	return commentref.Project(records, states), nil
}

// ReadCommentRecords reads the comments that query selects, within the
// caller's issue scope.
func ReadCommentRecords(ctx context.Context, store db.Storage, query db.CommentGraphQuery) ([]commentref.Record, error) {
	query.IssueScope = IssueScopeFromContext(ctx)
	data, err := store.ReadCommentGraph(ctx, query)
	if err != nil {
		return nil, InternalAPIError(err)
	}
	return ProjectCommentGraph(ctx, data)
}

// ResolveCommentReference finds the comment that input names on issue.
func ResolveCommentReference(ctx context.Context, store db.Storage, issue db.Issue, input string) (commentref.Record, error) {
	ref, err := commentref.Parse(input)
	if err != nil {
		return commentref.Record{}, CommentReferenceError(err)
	}
	project, err := ActiveProjectByID(ctx, store, issue.ProjectID)
	if err != nil {
		return commentref.Record{}, err
	}
	if ref.Project != "" && ref.Project != project.Name {
		return commentref.Record{}, CommentReferenceError(commentref.ErrNotFound)
	}
	data, err := store.ReadCommentGraph(ctx, db.CommentGraphQuery{
		ProjectID: issue.ProjectID, IssueScope: IssueScopeFromContext(ctx),
		Reference: &db.CommentGraphReference{UID: ref.UID, Suffix: ref.Suffix,
			IssueID: issue.ID, IssueShortID: ref.IssueRef},
	})
	if err != nil {
		return commentref.Record{}, InternalAPIError(err)
	}
	records := make([]commentref.Record, len(data.Comments))
	for index, record := range data.Comments {
		records[index] = graphRecord(record)
	}
	resolved, err := commentref.Resolve(records, issue.UID, input, project.Name)
	if err != nil {
		return commentref.Record{}, CommentReferenceError(err)
	}
	return resolved, nil
}

// RecordCommentResponseScope records the issues behind records for the check
// before the response is sent. Graph reads authorize inside their read
// transaction. Retain the issues that appear in the selected response so the
// response fence also catches a move after that transaction, including
// endpoints exposed only through backlinks.
func RecordCommentResponseScope(ctx context.Context, records, selected []commentref.Record) {
	issueByComment := make(map[string]int64, len(records))
	for _, record := range records {
		issueByComment[record.UID] = record.IssueID
	}
	for _, record := range selected {
		db.RecordIssueScopeTarget(ctx, record.IssueID)
		if record.Reply != nil {
			if issueID, ok := issueByComment[record.Reply.UID]; ok {
				db.RecordIssueScopeTarget(ctx, issueID)
			}
		}
		for _, link := range record.Backlinks {
			if issueID, ok := issueByComment[link.UID]; ok {
				db.RecordIssueScopeTarget(ctx, issueID)
			}
		}
		if record.BacklinksTruncated {
			// Omitted contributors still determine the partial-evidence flag.
			for _, contributor := range records {
				if contributor.ReplyToUID == record.UID {
					db.RecordIssueScopeTarget(ctx, contributor.IssueID)
				}
			}
		}
	}
}

// RecordVerificationResponseScope fences source issues for open refutation excerpts.
// If a refutation handle cannot be re-resolved against records, omit that excerpt
// rather than failing the whole show response.
func RecordVerificationResponseScope(ctx context.Context, records []commentref.Record, issueUID string, verification *db.Verification) {
	if verification == nil || len(verification.OpenRefutations) == 0 {
		return
	}
	project := projectNameForRecords(records, issueUID)
	kept := make([]db.OpenRefutation, 0, len(verification.OpenRefutations))
	for _, refutation := range verification.OpenRefutations {
		resolved := make([]int64, 0, 2)
		ok := true
		for _, handle := range []string{refutation.Refutation, refutation.Target} {
			if handle == "" {
				continue
			}
			record, err := commentref.Resolve(records, issueUID, handle, project)
			if err != nil {
				ok = false
				break
			}
			resolved = append(resolved, record.IssueID)
		}
		if !ok {
			continue
		}
		for _, issueID := range resolved {
			db.RecordIssueScopeTarget(ctx, issueID)
		}
		kept = append(kept, refutation)
	}
	verification.OpenRefutations = kept
}
