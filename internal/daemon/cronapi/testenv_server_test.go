package cronapi_test

import (
	"go.kenn.io/kata/internal/daemon/cronapi"
	"go.kenn.io/kata/internal/daemon/federationapi"
	"go.kenn.io/kata/internal/daemon/issueapi"
	"go.kenn.io/kata/internal/daemon/projectapi"
	"go.kenn.io/kata/internal/testenv"
)

func init() {
	testenv.NewServer = testenv.Routes(
		cronapi.Register,
		projectapi.Register,
		issueapi.Register,
		federationapi.Register,
	)
}
