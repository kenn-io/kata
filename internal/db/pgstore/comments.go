package pgstore

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/teammate"
	katauid "go.kenn.io/kata/internal/uid"
)

var commentSelect = `SELECT ` + commentColumns + ` FROM comments`

// CreateComment appends a comment and its issue.commented event atomically.
func (s *Store) CreateComment(ctx context.Context, params db.CreateCommentParams) (db.Comment, db.Event, error) {
	db.RetainCommentEvents(ctx)
	if err := teammate.Validate(params.Teammate); err != nil {
		return db.Comment{}, db.Event{}, err
	}
	if err := db.ValidateCommentReply("", params.ReplyToUID, params.ReplyKind); err != nil {
		return db.Comment{}, db.Event{}, err
	}
	var comment db.Comment
	var event db.Event
	var committedEvents []db.Event
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		comment, event, committedEvents = db.Comment{}, db.Event{}, nil
		projectUID, err := issueProjectUIDTx(ctx, tx, params.IssueID)
		if err != nil {
			return err
		}
		if err := db.CheckProjectAccessTransaction(ctx, tx, projectUID); err != nil {
			return err
		}
		issue, project, err := lockedIssueTx(ctx, tx, params.IssueID, false)
		if err != nil {
			return err
		}
		if err := ensureProjectWritableTx(ctx, tx, project.ID); err != nil {
			return err
		}
		effectiveActor, err := effectiveLocalMutationActorTx(ctx, tx, project.ID, params.Author)
		if err != nil {
			return err
		}
		commentUID, err := katauid.New()
		if err != nil {
			return fmt.Errorf("generate comment uid: %w", err)
		}
		localParams := params
		localParams.Author = effectiveActor
		if err := validateLocalCommentReplyTx(ctx, tx, commentUID, localParams, issue); err != nil {
			return err
		}
		createdAt := nowStoredTimestamp()
		comment, err = scanComment(tx.QueryRowContext(ctx,
			`INSERT INTO comments(uid, issue_id, author, body, created_at, teammate, reply_to_uid, reply_kind)
			 VALUES($1,$2,$3,$4,$5,NULLIF($6, ''),NULLIF($7, ''),NULLIF($8, ''))
			 RETURNING `+commentColumns,
			commentUID, issue.ID, effectiveActor, params.Body, createdAt, params.Teammate, params.ReplyToUID, params.ReplyKind,
		))
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE issues SET updated_at = $1 WHERE id = $2`, createdAt, issue.ID); err != nil {
			return mapSQLError(err, nil)
		}
		payload, err := json.Marshal(struct {
			ReplyToUID             string `json:"reply_to_uid,omitempty"`
			ReplyKind              string `json:"reply_kind,omitempty"`
			CommentUID             string `json:"comment_uid"`
			Author                 string `json:"author"`
			Teammate               string `json:"teammate,omitempty"`
			Body                   string `json:"body"`
			CreatedAt              string `json:"created_at"`
			IdempotencyKey         string `json:"idempotency_key,omitempty"`
			IdempotencyFingerprint string `json:"idempotency_fingerprint,omitempty"`
		}{
			ReplyToUID: params.ReplyToUID, ReplyKind: params.ReplyKind,
			CommentUID:             comment.UID,
			Author:                 comment.Author,
			Teammate:               comment.Teammate,
			Body:                   comment.Body,
			CreatedAt:              createdAt,
			IdempotencyKey:         params.IdempotencyKey,
			IdempotencyFingerprint: params.IdempotencyFingerprint,
		})
		if err != nil {
			return fmt.Errorf("marshal comment payload: %w", err)
		}
		input := issueEventInput(issue, project, "issue.commented", effectiveActor, string(payload))
		if params.ReplyToUID != "" {
			var id int64
			var uid string
			relatedArgs := []any{}
			replyTargetPredicate := db.CommentUIDHandleLookupPredicate("c.uid", params.ReplyToUID, &relatedArgs, dollarPlaceholder, db.CommentDisplayPostgres)
			projectPlaceholder := dollarPlaceholder(len(relatedArgs) + 1)
			relatedArgs = append(relatedArgs, project.ID)
			err := tx.QueryRowContext(ctx, `SELECT i.id,i.uid FROM comments c JOIN issues i ON i.id=c.issue_id WHERE `+replyTargetPredicate+` AND i.project_id=`+projectPlaceholder, relatedArgs...).Scan(&id, &uid)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("lookup reply target issue: %w", err)
			}
			if err == nil && id != issue.ID {
				input.RelatedIssueID, input.RelatedIssueUID = &id, &uid
			}
		}
		event, err = s.insertEventTx(ctx, tx, input)
		if err != nil {
			return err
		}
		comment, err = scanComment(tx.QueryRowContext(ctx, commentSelect+` WHERE id=$1`, comment.ID))
		if err != nil {
			return err
		}
		displayContribution := db.DisplayContribution(event.Type, []byte(event.Payload))
		comment.AttributedTeammate = &displayContribution
		committedEvents = []db.Event{event}
		if hook := db.CommentMetadataPolicy(ctx); hook != nil {
			updates, err := hook(ctx, tx, issue, comment)
			if err != nil {
				return err
			}
			for _, update := range db.CoalesceCommentMetadataUpdates(updates) {
				result, err := s.patchIssueMetadata(ctx, db.PatchIssueMetadataIn{
					IssueID: update.IssueID, Actor: effectiveActor, Patch: update.Patch,
				}, func(_ context.Context, run transactionFunc) error { return run(tx) })
				if err != nil {
					return err
				}
				if result.Changed {
					committedEvents = append(committedEvents, result.Event)
				}
			}
		}
		return nil
	})
	if err == nil {
		db.RetainCommentEvents(ctx, committedEvents...)
	}
	return comment, event, err
}

// EditComment changes only the body and emits an event when the value changes.
func (s *Store) EditComment(
	ctx context.Context,
	params db.EditCommentParams,
) (db.Comment, *db.Event, bool, error) {
	return s.editComment(ctx, params, s.withSerializableTx)
}

func (s *Store) editComment(
	ctx context.Context,
	params db.EditCommentParams,
	runTx func(context.Context, transactionFunc) error,
) (db.Comment, *db.Event, bool, error) {
	params.CommentUID = strings.TrimSpace(params.CommentUID)
	if params.CommentUID == "" {
		return db.Comment{}, nil, false, db.ErrNotFound
	}
	if strings.TrimSpace(params.Body) == "" {
		return db.Comment{}, nil, false, errors.New("comment body is required")
	}

	var comment db.Comment
	var event *db.Event
	var changed bool
	err := runTx(ctx, func(tx *sql.Tx) error {
		comment, event, changed = db.Comment{}, nil, false
		issue, project, err := lockedIssueTx(ctx, tx, params.IssueID, false)
		if err != nil {
			return err
		}
		commentArgs := []any{issue.ID}
		commentUIDPredicate := db.CommentUIDLookupPredicate(
			"uid", params.CommentUID, &commentArgs, dollarPlaceholder, db.CommentDisplayPostgres,
		)
		comment, err = scanComment(tx.QueryRowContext(ctx,
			commentSelect+` WHERE issue_id = $1 AND `+commentUIDPredicate+` FOR UPDATE`, commentArgs...))
		if err != nil {
			return err
		}
		if comment.Body == params.Body {
			return db.HydrateCommentDisplayTx(ctx, tx, []*db.Comment{&comment}, dollarPlaceholder, db.CommentDisplayPostgres)
		}
		var externallyOwned bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1
			FROM import_mappings m
			JOIN comments c ON c.id = m.comment_id AND c.issue_id = m.issue_id
			JOIN external_root_bindings b
			  ON b.project_id = m.project_id
			 AND b.issue_id = m.issue_id
			 AND m.source = 'connector:' || b.connector_instance || ':binding:' || b.uid
			WHERE m.object_type = 'comment' AND m.comment_id = $1 AND b.active = 1
		)`, comment.ID).Scan(&externallyOwned); err != nil {
			return fmt.Errorf("check external comment ownership: %w", mapSQLError(err, nil))
		}
		if externallyOwned {
			return db.ErrExternalCommentContentOwned
		}
		editedAt := nowStoredTimestamp()
		comment, err = scanComment(tx.QueryRowContext(ctx,
			`UPDATE comments SET body = $1, edited_at = $3 WHERE id = $2
			 RETURNING `+commentColumns, params.Body, comment.ID, editedAt))
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE issues SET updated_at = $1 WHERE id = $2`, editedAt, issue.ID); err != nil {
			return mapSQLError(err, nil)
		}
		payload, err := json.Marshal(struct {
			CommentUID string `json:"comment_uid"`
			Body       string `json:"body"`
			EditedAt   string `json:"edited_at"`
		}{
			CommentUID: comment.UID,
			Body:       comment.Body,
			EditedAt:   editedAt,
		})
		if err != nil {
			return fmt.Errorf("marshal comment edit payload: %w", err)
		}
		created, err := s.insertEventTx(ctx, tx,
			issueEventInput(issue, project, "issue.comment_edited", params.Actor, string(payload)))
		if err != nil {
			return err
		}
		event, changed = &created, true
		return db.HydrateCommentDisplayTx(ctx, tx, []*db.Comment{&comment}, dollarPlaceholder, db.CommentDisplayPostgres)
	})
	return comment, event, changed, err
}

// RewriteAuthorIdentity rewrites exact current-state attribution within one
// active, non-federated project and emits a project audit event when rows move.
func (s *Store) RewriteAuthorIdentity(
	ctx context.Context,
	params db.RewriteAuthorIdentityParams,
) (db.RewriteAuthorIdentityResult, error) {
	from := strings.TrimSpace(params.From)
	to := strings.TrimSpace(params.To)
	if from == "" {
		return db.RewriteAuthorIdentityResult{}, errors.New("from author is required")
	}
	if to == "" {
		return db.RewriteAuthorIdentityResult{}, errors.New("to author is required")
	}

	var result db.RewriteAuthorIdentityResult
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		result = db.RewriteAuthorIdentityResult{}
		project, err := scanProject(tx.QueryRowContext(ctx,
			projectSelect+` WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`, params.ProjectID))
		if err != nil {
			return err
		}
		var role string
		err = tx.QueryRowContext(ctx,
			`SELECT role FROM federation_bindings WHERE project_id = $1`, project.ID).Scan(&role)
		if err == nil {
			return &db.ProjectFederatedError{Role: db.FederationRole(role)}
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return mapSQLError(err, nil)
		}

		updatedAt := nowStoredTimestamp()
		result.IssueAuthors, err = execRowsAffected(ctx, tx, `
			UPDATE issues SET author = $1, updated_at = $2
			 WHERE project_id = $3 AND author = $4`, to, updatedAt, project.ID, from)
		if err != nil {
			return fmt.Errorf("rewrite issue authors: %w", err)
		}
		ownerRevision := ""
		if from != to {
			ownerRevision = ", revision = revision + 1"
		}
		result.IssueOwners, err = execRowsAffected(ctx, tx, `
			UPDATE issues SET owner = $1, updated_at = $2`+ownerRevision+`
			 WHERE project_id = $3 AND owner = $4`, to, updatedAt, project.ID, from)
		if err != nil {
			return fmt.Errorf("rewrite issue owners: %w", err)
		}
		result.CommentAuthors, err = execRowsAffected(ctx, tx, `
			UPDATE comments SET author = $1
			 WHERE author = $2
			   AND issue_id IN (SELECT id FROM issues WHERE project_id = $3)`, to, from, project.ID)
		if err != nil {
			return fmt.Errorf("rewrite comment authors: %w", err)
		}
		result.LinkAuthors, err = execRowsAffected(ctx, tx, `
			UPDATE links SET author = $1
			 WHERE author = $2
			   AND from_issue_id IN (SELECT id FROM issues WHERE project_id = $3)`, to, from, project.ID)
		if err != nil {
			return fmt.Errorf("rewrite link authors: %w", err)
		}
		result.TotalCount = result.Total()
		result.Changed = result.TotalCount > 0
		if !result.Changed {
			return nil
		}
		payload, err := json.Marshal(struct {
			ProjectUID     string `json:"project_uid"`
			From           string `json:"from"`
			To             string `json:"to"`
			IssueAuthors   int64  `json:"issue_authors"`
			IssueOwners    int64  `json:"issue_owners"`
			CommentAuthors int64  `json:"comment_authors"`
			LinkAuthors    int64  `json:"link_authors"`
			Total          int64  `json:"total"`
			UpdatedAt      string `json:"updated_at"`
		}{
			ProjectUID: project.UID, From: from, To: to,
			IssueAuthors: result.IssueAuthors, IssueOwners: result.IssueOwners,
			CommentAuthors: result.CommentAuthors, LinkAuthors: result.LinkAuthors,
			Total: result.TotalCount, UpdatedAt: updatedAt,
		})
		if err != nil {
			return fmt.Errorf("marshal author rewrite payload: %w", err)
		}
		created, err := s.insertEventTx(ctx, tx, eventInsert{
			ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
			Type: "project.author_rewritten", Actor: params.Actor, Payload: string(payload),
		})
		if err != nil {
			return err
		}
		result.Event = &created
		return nil
	})
	return result, err
}

// CommentBodyByID returns the current body for hook payload expansion.
func (s *Store) CommentBodyByID(ctx context.Context, id int64) (string, error) {
	var body string
	if err := s.QueryRowContext(ctx, `SELECT body FROM comments WHERE id = $1`, id).Scan(&body); err != nil {
		return "", mapSQLError(err, nil)
	}
	return body, nil
}

// CommentsByIssue returns comments in stable chronological order.
func (s *Store) CommentsByIssue(ctx context.Context, issueID int64) ([]db.Comment, error) {
	tx, err := s.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx,
		commentSelect+` WHERE issue_id = $1`, issueID)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	var comments []db.Comment
	for rows.Next() {
		comment, err := scanComment(rows)
		if err != nil {
			return nil, err
		}
		comments = append(comments, comment)
	}
	if err := rows.Err(); err != nil {
		return nil, mapSQLError(err, nil)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	pointers := make([]*db.Comment, len(comments))
	for i := range comments {
		pointers[i] = &comments[i]
	}
	if err := db.HydrateCommentDisplayTx(ctx, tx, pointers, dollarPlaceholder, db.CommentDisplayPostgres); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	sortCommentsByCreatedAt(comments)
	return comments, nil
}

// CommentIssueIDsByUIDs maps existing comment UIDs to their owning issue IDs.
func (s *Store) CommentIssueIDsByUIDs(ctx context.Context, uids []string) (map[string]int64, error) {
	issueIDs := make(map[string]int64, len(uids))
	requestedByIdentity := make(map[string][]string, len(uids))
	canonicalUIDs := make([]string, 0, len(uids))
	exactUIDs := make([]string, 0, len(uids))
	seenCanonical := make(map[string]struct{}, len(uids))
	seenExact := make(map[string]struct{}, len(uids))
	for _, requestedUID := range uids {
		identity := db.CanonicalCommentUID(requestedUID)
		requestedByIdentity[identity] = append(requestedByIdentity[identity], requestedUID)
		if katauid.Valid(identity) {
			if _, seen := seenCanonical[identity]; !seen {
				seenCanonical[identity] = struct{}{}
				canonicalUIDs = append(canonicalUIDs, identity)
			}
		} else if _, seen := seenExact[requestedUID]; !seen {
			seenExact[requestedUID] = struct{}{}
			exactUIDs = append(exactUIDs, requestedUID)
		}
	}
	matchedStorageUID := make(map[string]string, len(uids))
	lookup := func(column string, values []string) error {
		if len(values) == 0 {
			return nil
		}
		rows, err := s.QueryContext(ctx, `SELECT uid, issue_id FROM comments WHERE `+column+` = ANY($1::text[])`, values)
		if err != nil {
			return fmt.Errorf("comment issue ids by uids: %w", mapSQLError(err, nil))
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var storedUID string
			var issueID int64
			if err := rows.Scan(&storedUID, &issueID); err != nil {
				return fmt.Errorf("scan comment issue id: %w", mapSQLError(err, nil))
			}
			identity := db.CanonicalCommentUID(storedUID)
			requestedUIDs, wanted := requestedByIdentity[identity]
			if !wanted {
				continue
			}
			if prior, exists := matchedStorageUID[identity]; exists && prior != storedUID {
				return fmt.Errorf("comment issue ids by uids: comment UID %q has multiple case variants", identity)
			}
			matchedStorageUID[identity] = storedUID
			for _, requestedUID := range requestedUIDs {
				issueIDs[requestedUID] = issueID
			}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate comment issue ids: %w", mapSQLError(err, nil))
		}
		return nil
	}
	if err := lookup("uid", exactUIDs); err != nil {
		return nil, err
	}
	handles := make([]string, 0, len(canonicalUIDs))
	seenHandles := make(map[string]struct{}, len(canonicalUIDs))
	for _, identity := range canonicalUIDs {
		handle := strings.ToLower(identity[len(identity)-6:])
		if _, seen := seenHandles[handle]; seen {
			continue
		}
		seenHandles[handle] = struct{}{}
		handles = append(handles, handle)
	}
	if err := lookup("lower(substr(uid,21))", handles); err != nil {
		return nil, err
	}
	return issueIDs, nil
}

func sortCommentsByCreatedAt(comments []db.Comment) {
	slices.SortFunc(comments, func(a, b db.Comment) int {
		if order := a.CreatedAt.Compare(b.CreatedAt); order != 0 {
			return order
		}
		return cmp.Compare(a.ID, b.ID)
	})
}

func scanComment(row rowScanner) (db.Comment, error) {
	var comment db.Comment
	var createdAt string
	var teammate, replyTo, replyKind, editedAt sql.NullString
	err := row.Scan(
		&comment.ID, &comment.UID, &comment.IssueID, &comment.Author, &comment.Body, &createdAt, &teammate, &replyTo, &replyKind, &editedAt, &comment.AttributionView,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return db.Comment{}, db.ErrNotFound
	}
	comment.Teammate = teammate.String
	comment.ReplyToUID, comment.ReplyKind = replyTo.String, replyKind.String
	if err != nil {
		return db.Comment{}, mapSQLError(err, nil)
	}
	if editedAt.Valid {
		value, parseErr := parseStoredTime(editedAt.String)
		if parseErr != nil {
			return db.Comment{}, fmt.Errorf("parse comment edited_at: %w", parseErr)
		}
		comment.EditedAt = &value
	}
	comment.CreatedAt, err = parseStoredTime(createdAt)
	if err != nil {
		return db.Comment{}, fmt.Errorf("parse comment created_at: %w", err)
	}
	comment.SourceFallback(comment.Author, comment.Teammate)
	return comment, nil
}

func execRowsAffected(ctx context.Context, tx *sql.Tx, query string, args ...any) (int64, error) {
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, mapSQLError(err, nil)
	}
	return result.RowsAffected()
}

func dollarPlaceholder(n int) string { return fmt.Sprintf("$%d", n) }
