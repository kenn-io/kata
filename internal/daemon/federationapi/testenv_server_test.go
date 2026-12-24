package federationapi_test

import (
	"go.kenn.io/kata/internal/daemon/attachmentapi"
	"go.kenn.io/kata/internal/daemon/claimapi"
	"go.kenn.io/kata/internal/daemon/eventapi"
	"go.kenn.io/kata/internal/daemon/federationapi"
	"go.kenn.io/kata/internal/daemon/issueapi"
	"go.kenn.io/kata/internal/daemon/projectapi"
	"go.kenn.io/kata/internal/testenv"
)

func init() {
	testenv.NewServer = testenv.Routes(
		federationapi.Register,
		projectapi.Register,
		issueapi.Register,
		claimapi.Register,
		eventapi.Register,
		attachmentapi.Register,
	)
}
