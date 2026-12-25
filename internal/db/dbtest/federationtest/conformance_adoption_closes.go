package federationtest

import (
	"testing"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/dbtest/adoption"
)

func olderAdoptionCopy(t *testing.T, hub db.Storage, target db.Project, snapshots []db.Event) (string, int64, []db.RemoteEvent) {
	h := repeatedImportHub{hub: hub, target: target, first: snapshots}
	return h.repeatedImportCopy(t, target, func(_ string, fields map[string]any) {
		repeatedImportShiftUpdatedAt(t, fields, -time.Hour)
	})
}

func checkAdoptionCloses(t *testing.T, source db.Storage, backend dbtest.Backend) error {
	return adoption.Closes(t, source, backend.Open, adoptionHelpers(backend).Push, olderAdoptionCopy)
}

func checkAdoptionMovedClose(t *testing.T, source db.Storage, backend dbtest.Backend) error {
	return adoption.MovedClose(t, source, adoptionHelpers(backend).Push)
}

func checkAdoptionSyncedClose(t *testing.T, source db.Storage, backend dbtest.Backend) error {
	return adoption.SyncedClose(t, source, adoptionHelpers(backend).Push, dbtest.PortableNativeEvent)
}

func checkAdoptionRejoin(reopened bool) func(*testing.T, db.Storage, dbtest.Backend) error {
	return func(t *testing.T, source db.Storage, backend dbtest.Backend) error {
		adoption.Rejoin(t, source, backend.Open, dbtest.PortableNativeEvent, reopened)
		return nil
	}
}
