package db

import (
	"context"
	"fmt"
)

// RelayProjectTooLargeError reports a project whose signed checkpoint would
// exceed the relay checkpoint capacity.
type RelayProjectTooLargeError struct {
	ProjectUID string
	Bytes      int64
	Capacity   int64
}

func (e *RelayProjectTooLargeError) Error() string {
	return fmt.Sprintf("relay project %s checkpoint is %d bytes; the capacity is %d bytes", e.ProjectUID, e.Bytes, e.Capacity)
}

// RelayCheckpointSize is the measured checkpoint size of one project against
// the capacity that applies to it.
type RelayCheckpointSize struct {
	Bytes    int64
	Capacity int64
}

// CapacityError returns the refusal for a size above capacity, or nil.
func (s RelayCheckpointSize) CapacityError(projectUID string) error {
	if s.Bytes > s.Capacity {
		return &RelayProjectTooLargeError{ProjectUID: projectUID, Bytes: s.Bytes, Capacity: s.Capacity}
	}
	return nil
}

// RelayCheckpointMeasurer reports the checkpoint size a root would build for a
// project right now, without creating a checkpoint.
type RelayCheckpointMeasurer interface {
	RelayCheckpointSize(ctx context.Context, projectID int64) (RelayCheckpointSize, error)
}

// RootResetSnapshotBytes is the size a checkpoint counts against the capacity.
func RootResetSnapshotBytes(snapshot RootResetSnapshot) int64 {
	return int64(len(snapshot.Events) + len(snapshot.Entities) + len(snapshot.Provenance) + len(snapshot.Artifacts))
}
