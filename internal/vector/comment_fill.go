package vector

import (
	"context"

	"go.kenn.io/kata/internal/db"
	kitvec "go.kenn.io/kit/vector"
)

// FillComments limits each cycle so new issues get a turn during backfill.
// Saved batches become searchable while the rest of the pass runs.
func (ix *Index) FillComments(ctx context.Context, key string, gen kitvec.Generation, source db.Storage, enc kitvec.EncodeFunc, scanBatch int, batchOptions []kitvec.BatchOption, admit func(context.Context, string) (bool, error), progress func(int64)) error {
	if !ix.commentsEnabled.Load() {
		return nil
	}
	if err := ix.ensureBuilding(ctx, ix.comments, key, gen); err != nil {
		return err
	}
	if err := ix.comments.lifecycle.SetGenerationState(ctx, key, kitvec.StateActive); err != nil {
		return err
	}
	if err := ix.reclaimOthers(ctx, ix.comments, key, true); err != nil {
		return err
	}
	s := &commentFillStore{Store: ix.comments.flowStore, index: ix, source: source, admit: admit}
	var pending int64
	if ix.pg == nil {
		coverage, err := ix.comments.store.Coverage(ctx, key, "")
		if err != nil {
			return err
		}
		pending = coverage.Backlog
	} else {
		err := ix.db.QueryRowContext(ctx, `SELECT count(*) FROM comment_vector_mirror m
			WHERE NOT EXISTS (SELECT 1 FROM comment_vector_stamps s
			WHERE s.generation_id = (SELECT id FROM comment_vector_generations WHERE gen_key = $1)
			AND s.doc_key=m.comment_uid AND s.revision=m.content_revision)`, key).Scan(&pending)
		if err != nil {
			return err
		}
	}
	if progress != nil {
		progress(pending)
	}
	onDocument := func(bool) {
		pending--
		if progress != nil {
			progress(pending)
		}
	}
	_, err := fill(ctx, s, key, beforeDispatch(enc, s.checkBatch), scanBatch, batchOptions, onDocument, s.prepare, s.deferEncodedDocument, kitvec.WithFillDocumentLimit[string](128))
	return err
}

// Kit batches texts across documents. Retain their origins only for the
// current page so every dispatch, including isolated retries, can recheck them.
type commentFillStore struct {
	kitvec.Store[string, string]
	index  *Index
	source db.Storage
	admit  func(context.Context, string) (bool, error)
	dispatchPage
}

func (s *commentFillStore) PendingForGeneration(ctx context.Context, key string, after *string, limit int) ([]kitvec.Pending[string], error) {
	pending, err := s.Store.PendingForGeneration(ctx, key, after, limit)
	if err != nil {
		return nil, err
	}
	s.resetPage(len(pending))
	return pending, nil
}

func (s *commentFillStore) checkBatch(ctx context.Context, texts []string) error {
	s.dispatchMu.Lock()
	defer s.dispatchMu.Unlock()
	ids, complete := s.batchDocuments(texts)
	if !complete {
		return errDispatchDeferred
	}
	owners, err := s.index.commentOwners(ctx, s.index.db, ids)
	if err != nil {
		return err
	}
	projects := make(map[string]bool)
	var scope []string
	for _, uid := range ids {
		owner, found := owners[uid]
		if !found || !db.ProjectAttributionVisible(ctx, owner.projectUID) {
			return errDispatchDeferred
		}
		if !projects[owner.projectUID] {
			if s.admit != nil {
				ok, err := s.admit(ctx, owner.projectUID)
				if err != nil {
					return err
				}
				if !ok {
					return errDispatchDeferred
				}
			}
			projects[owner.projectUID] = true
			scope = append(scope, owner.projectUID)
		}
	}
	// An admission check can itself change the canonical projection. Read
	// only the admitted projects, after all checks and before sending bytes.
	current, err := s.source.CommentContentByUIDs(db.WithAuthorizedProjects(ctx, scope), ids)
	if err != nil {
		return err
	}
	if len(current) != len(ids) {
		return errDispatchDeferred
	}
	for _, c := range current {
		owner := owners[c.UID]
		if owner.projectUID != c.ProjectUID || owner.issueUID != c.IssueUID || s.prepared[c.UID].Content != c.Body {
			return errDispatchDeferred
		}
	}
	return nil
}

func (s *commentFillStore) SaveVectors(ctx context.Context, key, doc string, revision any, vectors []kitvec.ChunkVector) error {
	s.dispatchMu.Lock()
	deferred := s.deferred[doc]
	s.dispatchMu.Unlock()
	if deferred {
		return kitvec.ErrStale
	}
	return s.Store.SaveVectors(ctx, key, doc, revision, vectors)
}
