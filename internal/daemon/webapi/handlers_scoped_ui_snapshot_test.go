package webapi_test

import (
	"context"
	"sync/atomic"

	"go.kenn.io/kata/internal/db"
)

// projectionCountingUIStore instruments the browser read store so a test can
// prove which snapshot requests perform projection reads.
type projectionCountingUIStore struct {
	db.Storage
	db.UIStore
	snapshotReads atomic.Int64
	subtreeReads  atomic.Int64
	issueReads    atomic.Int64
	projectReads  atomic.Int64
	scopeReads    atomic.Int64
}

func (s *projectionCountingUIStore) ReadUISnapshot(
	ctx context.Context, query db.UISnapshotQuery,
) (db.UISnapshotData, error) {
	s.snapshotReads.Add(1)
	return s.UIStore.ReadUISnapshot(ctx, query)
}

func (s *projectionCountingUIStore) IssueScopedMembers(
	ctx context.Context, scope db.APITokenScope,
) ([]db.Issue, error) {
	s.subtreeReads.Add(1)
	return s.Storage.IssueScopedMembers(ctx, scope)
}

func (s *projectionCountingUIStore) IssueByUID(ctx context.Context, uid string, include db.IncludeDeleted) (db.Issue, error) {
	s.issueReads.Add(1)
	return s.Storage.IssueByUID(ctx, uid, include)
}
func (s *projectionCountingUIStore) ProjectByID(ctx context.Context, id int64) (db.Project, error) {
	s.projectReads.Add(1)
	return s.Storage.ProjectByID(ctx, id)
}
func (s *projectionCountingUIStore) IssueInScope(ctx context.Context, scope db.APITokenScope, ids ...int64) (bool, error) {
	s.scopeReads.Add(1)
	return s.Storage.IssueInScope(ctx, scope, ids...)
}
