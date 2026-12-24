package eventapi_test

import (
	"go.kenn.io/kata/internal/daemon/cronapi"
	"go.kenn.io/kata/internal/daemon/eventapi"
	"go.kenn.io/kata/internal/daemon/issueapi"
	"go.kenn.io/kata/internal/daemon/projectapi"
	"go.kenn.io/kata/internal/testenv"
)

func init() {
	testenv.NewServer = testenv.Routes(
		eventapi.Register,
		cronapi.Register,
		issueapi.Register,
		projectapi.Register,
	)
}
