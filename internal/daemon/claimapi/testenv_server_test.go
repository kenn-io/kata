package claimapi_test

import (
	"go.kenn.io/kata/internal/daemon/claimapi"
	"go.kenn.io/kata/internal/daemon/federationapi"
	"go.kenn.io/kata/internal/daemon/issueapi"
	"go.kenn.io/kata/internal/daemon/projectapi"
	"go.kenn.io/kata/internal/testenv"
)

func init() {
	testenv.NewServer = testenv.Routes(
		claimapi.Register,
		issueapi.Register,
		federationapi.Register,
		projectapi.Register,
	)
}
