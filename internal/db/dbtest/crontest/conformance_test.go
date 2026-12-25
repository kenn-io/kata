package crontest_test

import (
	"testing"

	"go.kenn.io/kata/internal/db/dbtest/crontest"
	"go.kenn.io/kata/internal/db/dbtest/stores"
)

func TestSQLiteConformance(t *testing.T) { stores.RunSQLite(t, crontest.Scenarios) }

func TestPostgresConformance(t *testing.T) { stores.RunPostgres(t, crontest.Scenarios) }
