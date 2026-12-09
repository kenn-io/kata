package tickticksync

import (
	"context"
	"errors"

	"go.kenn.io/kata/internal/db"
)

type failPublicationAttachStore struct {
	db.Storage
	db.IssuePublicationStore
}

func (s *failPublicationAttachStore) AttachIssuePublication(context.Context, db.IssuePublicationAttach) (db.ImportMapping, []db.Event, error) {
	return db.ImportMapping{}, nil, errors.New("injected attachment failure")
}
