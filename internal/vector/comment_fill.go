package vector

import (
	"context"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	kitvec "go.kenn.io/kit/vector"
)

// CommentBacklog counts comments still waiting for vectors in this generation.
func (ix *Index) CommentBacklog(ctx context.Context, key string) (int64, error) {
	if ix.pg != nil {
		return ix.pg.backlog(ctx, key, ix.comments.prefix, "comment_uid")
	}
	state, err := ix.generationState(ctx, ix.comments, key)
	if err != nil {
		return 0, err
	}
	if state == "" {
		var count int64
		err := ix.db.QueryRowContext(ctx, "SELECT count(*) FROM comment_mirror").Scan(&count)
		return count, err
	}
	coverage, err := ix.comments.store.Coverage(ctx, key, "")
	return coverage.Backlog, err
}

// FillComments yields between pages when new issue work arrives.
// Saved batches become searchable while the rest of the pass runs.
func (ix *Index) FillComments(ctx context.Context, key string, gen kitvec.Generation, source db.Storage, enc kitvec.EncodeFunc, scanBatch int, batchOptions []kitvec.BatchOption, admit func(context.Context, string) (bool, error), progress func(int64), wake <-chan struct{}) error {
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
	s := &commentFillStore{Store: ix.comments.flowStore, index: ix, source: source, admit: admit, wake: wake}
	pending, err := ix.CommentBacklog(ctx, key)
	if err != nil {
		return err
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
	_, err = fill(ctx, s, key, beforeDispatch(enc, s.checkBatch), scanBatch, batchOptions, onDocument, s.prepare, s.deferEncodedDocument)
	return err
}

// Kit batches texts across documents. Retain their origins only for the
// current page so every dispatch, including isolated retries, can recheck them.
type commentFillStore struct {
	kitvec.Store[string, string]
	index  *Index
	source db.Storage
	admit  func(context.Context, string) (bool, error)
	wake   <-chan struct{}
	dispatchPage
}

func (s *commentFillStore) PendingForGeneration(ctx context.Context, key string, after *string, limit int) ([]kitvec.Pending[string], error) {
	if s.prepared != nil && len(s.wake) > 0 {
		return nil, nil
	}
	pending, err := s.Store.PendingForGeneration(ctx, key, after, min(limit, 128))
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
		if !found || !feddb.ProjectAttributionVisible(ctx, owner.projectUID) {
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
