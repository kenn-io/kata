package sqlitestore_test

import (
	"testing"

	"go.kenn.io/kata/internal/db/dbtest"
)

func TestFederationHistoryPageRoundTripAndClear(t *testing.T) {
	dbtest.RunFederationHistory(t, openTestDB(t))
}
