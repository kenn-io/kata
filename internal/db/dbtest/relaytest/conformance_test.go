package relaytest_test

import (
	"testing"

	"go.kenn.io/kata/internal/db/dbtest/relaytest"
	"go.kenn.io/kata/internal/db/dbtest/stores"
)

func TestSQLiteConformance(t *testing.T) { stores.RunSQLite(t, relaytest.Scenarios) }

func TestPostgresConformance(t *testing.T) { stores.RunPostgres(t, relaytest.Scenarios) }
