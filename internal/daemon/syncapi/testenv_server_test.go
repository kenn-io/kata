package syncapi_test

import (
	"go.kenn.io/kata/internal/daemon/issueapi"
	"go.kenn.io/kata/internal/daemon/projectapi"
	"go.kenn.io/kata/internal/daemon/syncapi"
	"go.kenn.io/kata/internal/testenv"
)

func init() {
	testenv.NewServer = testenv.Routes(
		syncapi.Register,
		projectapi.Register,
		issueapi.Register,
	)
}
