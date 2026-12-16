package vector

import (
	"context"
	"errors"
	"sync"

	"go.kenn.io/kata/internal/db"
	kitvec "go.kenn.io/kit/vector"
)

// FillComments publishes partial coverage as it goes, independently of issue
// cutover. Bound each pass so a large thread can't starve new issue work.
func (ix *Index) FillComments(ctx context.Context, key string, gen kitvec.Generation, source db.Storage, enc kitvec.EncodeFunc, scanBatch int, batchOptions []kitvec.BatchOption, admit func(context.Context, string) (bool, error)) (bool, error) {
	if !ix.commentsEnabled.Load() {
		return false, nil
	}
	if err := ix.ensureBuilding(ctx, ix.comments, key, gen); err != nil {
		return false, err
	}
	if err := ix.comments.lifecycle.SetGenerationState(ctx, key, kitvec.StateActive); err != nil {
		return false, err
	}
	if err := ix.reclaimOthers(ctx, ix.comments, key, true); err != nil {
		return false, err
	}
	s := &commentFillStore{Store: ix.comments.flowStore, index: ix, source: source, admit: admit}
	stats, err := fill(ctx, s, key, s.beforeDispatch(enc), scanBatch, batchOptions, nil, s.prepare, s.deferDocument, kitvec.WithFillDocumentLimit[string](mirrorPageSize))
	return stats.Documents+stats.Skipped+stats.Stale >= mirrorPageSize, err
}

// Kit batches texts across documents. Retain their origins only for the
// current page so every dispatch, including isolated retries, can recheck them.
type commentFillStore struct {
	kitvec.Store[string, string]
	index    *Index
	source   db.Storage
	admit    func(context.Context, string) (bool, error)
	mu       sync.Mutex
	page     map[string]preparedDocument
	deferred map[string]bool
}

func (s *commentFillStore) PendingForGeneration(ctx context.Context, key string, after *string, limit int) ([]kitvec.Pending[string], error) {
	s.page = make(map[string]preparedDocument)
	s.deferred = make(map[string]bool)
	return s.Store.PendingForGeneration(ctx, key, after, limit)
}

func (s *commentFillStore) prepare(_ context.Context, doc kitvec.Pending[string]) ([]kitvec.PreparedChunk, error) {
	chunks, texts := prepareDocument(doc.Content)
	s.page[doc.Doc] = preparedDocument{Pending: doc, texts: texts}
	return chunks, nil
}

func (s *commentFillStore) beforeDispatch(enc kitvec.EncodeFunc) kitvec.EncodeFunc {
	return func(ctx context.Context, texts []string) ([][]float32, error) {
		if err := s.checkBatch(ctx, texts); err != nil {
			return nil, err
		}
		return enc(ctx, texts)
	}
}

func (s *commentFillStore) checkBatch(ctx context.Context, texts []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	batch := make(map[string]bool, len(texts))
	for _, text := range texts {
		batch[text] = true
	}
	var ids []string
	for uid, doc := range s.page {
		matched := false
		for _, text := range doc.texts {
			if _, found := batch[text]; found {
				matched = true
				batch[text] = false
			}
		}
		if matched {
			ids = append(ids, uid)
		}
	}
	// Fail closed if an encoder input cannot be tied to a prepared document.
	for _, unknown := range batch {
		if unknown {
			return errDispatchDeferred
		}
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
	if len(current) != len(ids) || !s.index.commentsEnabled.Load() {
		return errDispatchDeferred
	}
	for _, c := range current {
		owner := owners[c.UID]
		if owner.projectUID != c.ProjectUID || owner.issueUID != c.IssueUID || s.page[c.UID].Content != c.Body {
			return errDispatchDeferred
		}
	}
	return nil
}

func (s *commentFillStore) deferDocument(doc string, err error) bool {
	if !errors.Is(err, errDispatchDeferred) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deferred[doc] = true
	return true
}

func (s *commentFillStore) SaveVectors(ctx context.Context, key, doc string, revision any, vectors []kitvec.ChunkVector) error {
	s.mu.Lock()
	deferred := s.deferred[doc]
	s.mu.Unlock()
	if deferred {
		return kitvec.ErrStale
	}
	return s.Store.SaveVectors(ctx, key, doc, revision, vectors)
}
