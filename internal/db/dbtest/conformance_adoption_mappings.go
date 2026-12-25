package dbtest

import (
	"testing"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest/adoption"
)

func adoptionHelpers(backend Backend) adoption.Helpers {
	return adoption.Helpers{
		Open:          backend.Open,
		PortableEvent: PortableNativeEvent,
		PushBaseline:  pushRepeatedImportBaseline,
		LabelNames:    importLabelNames,
	}
}

func withAdoptionHelpers(check func(*testing.T, db.Storage, adoption.Helpers) error) func(*testing.T, db.Storage, Backend) error {
	return func(t *testing.T, source db.Storage, backend Backend) error {
		return check(t, source, adoptionHelpers(backend))
	}
}
