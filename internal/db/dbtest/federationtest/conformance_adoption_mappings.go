package federationtest

import (
	"testing"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/dbtest/adoption"
)

func adoptionHelpers(backend dbtest.Backend) adoption.Helpers {
	return adoption.Helpers{
		Open:          backend.Open,
		PortableEvent: dbtest.PortableNativeEvent,
		PushBaseline:  pushRepeatedImportBaseline,
		LabelNames:    dbtest.ImportLabelNames,
	}
}

func withAdoptionHelpers(check func(*testing.T, db.Storage, adoption.Helpers) error) func(*testing.T, db.Storage, dbtest.Backend) error {
	return func(t *testing.T, source db.Storage, backend dbtest.Backend) error {
		return check(t, source, adoptionHelpers(backend))
	}
}
