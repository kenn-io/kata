package dbtest

import (
	"testing"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest/adoption"
)

func withAdoptionHelpers(check func(*testing.T, db.Storage, adoption.Helpers) error) func(*testing.T, db.Storage, Backend) error {
	return func(t *testing.T, source db.Storage, backend Backend) error {
		return check(t, source, adoption.Helpers{
			Open:          backend.Open,
			PortableEvent: portableNativeEvent,
			PushBaseline:  pushRepeatedImportBaseline,
			LabelNames:    importLabelNames,
		})
	}
}
