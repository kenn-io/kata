package eventtest_test

import (
	"testing"

	"go.kenn.io/kata/internal/db/dbtest/eventtest"
	"go.kenn.io/kata/internal/db/dbtest/stores"
)

func TestSQLiteConformance(t *testing.T) { stores.RunSQLite(t, eventtest.Scenarios) }

func TestPostgresConformance(t *testing.T) { stores.RunPostgres(t, eventtest.Scenarios) }
