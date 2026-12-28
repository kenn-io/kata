package attachmentapi_test

import (
	"go.kenn.io/kata/internal/daemon/attachmentapi"
	"go.kenn.io/kata/internal/daemon/claimapi"
	"go.kenn.io/kata/internal/daemon/issueapi"
	"go.kenn.io/kata/internal/daemon/projectapi"
	"go.kenn.io/kata/internal/testenv"
)

func init() {
	testenv.NewServer = testenv.Routes(
		attachmentapi.Register,
		issueapi.Register,
		projectapi.Register,
		claimapi.Register,
	)
}
