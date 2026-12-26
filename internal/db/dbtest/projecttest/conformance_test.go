package projecttest_test

import (
	"testing"

	"go.kenn.io/kata/internal/db/dbtest/projecttest"
	"go.kenn.io/kata/internal/db/dbtest/stores"
)

func TestSQLiteConformance(t *testing.T) { stores.RunSQLite(t, projecttest.Scenarios) }

func TestPostgresConformance(t *testing.T) { stores.RunPostgres(t, projecttest.Scenarios) }
