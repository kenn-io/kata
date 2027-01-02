package sqlitestore_test

import (
	"go.kenn.io/kata/internal/daemon/federationapi"
	"go.kenn.io/kata/internal/daemon/issueapi"
	"go.kenn.io/kata/internal/testenv"
)

func init() {
	testenv.NewServer = testenv.Routes(federationapi.Register, issueapi.Register)
}
