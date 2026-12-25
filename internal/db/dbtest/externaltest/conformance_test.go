package externaltest_test

import (
	"testing"

	"go.kenn.io/kata/internal/db/dbtest/externaltest"
	"go.kenn.io/kata/internal/db/dbtest/stores"
)

func TestSQLiteConformance(t *testing.T) { stores.RunSQLite(t, externaltest.Scenarios) }

func TestPostgresConformance(t *testing.T) { stores.RunPostgres(t, externaltest.Scenarios) }
