package db

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

type projectionWakeStore struct{ err error }

func (s projectionWakeStore) MaterializeFederatedProject(context.Context, int64) error { return s.err }

func TestFederationProjectionWakeAfterCommit(t *testing.T) {
	count := 0
	ctx := WithFederationProjectionWake(t.Context(), func() { count++ })
	require.NoError(t, MaterializeFederatedEvents(ctx, projectionWakeStore{}, 1, []string{"duplicate"}))
	require.Equal(t, 1, count, "a successful duplicate repair must wake after projection")
	require.Error(t, MaterializeFederatedEvents(ctx, projectionWakeStore{err: errors.New("rollback")}, 1, nil))
	require.Equal(t, 1, count, "a failed transaction must not wake")
}
