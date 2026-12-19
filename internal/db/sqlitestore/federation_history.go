package sqlitestore

import (
	"context"

	"go.kenn.io/kata/internal/db"
)

// FederationHistory reads a page from the local audit copy.
func (s *Store) FederationHistory(ctx context.Context, projectID int64, issueUID string, after int64, limit int) (db.FederationHistoryPage, error) {
	return db.ReadFederationHistory(ctx, s, projectID, issueUID, after, limit)
}

// PutFederationHistoryPage writes retained events and advances the checkpoint together.
func (s *Store) PutFederationHistoryPage(ctx context.Context, page db.FederationHistoryPage) error {
	return db.WriteFederationHistory(ctx, s, page)
}

// ClearFederationHistory removes one issue’s audit transfer and events.
func (s *Store) ClearFederationHistory(ctx context.Context, projectID int64, issueUID string) (int64, error) {
	return db.DeleteFederationHistory(ctx, s, projectID, issueUID)
}
