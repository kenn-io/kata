package federationtest_test

import (
	"testing"

	"go.kenn.io/kata/internal/db/dbtest/federationtest"
	"go.kenn.io/kata/internal/db/dbtest/stores"
)

func TestSQLiteConformance(t *testing.T) { stores.RunSQLite(t, federationtest.Scenarios) }

func TestPostgresConformance(t *testing.T) { stores.RunPostgres(t, federationtest.Scenarios) }
