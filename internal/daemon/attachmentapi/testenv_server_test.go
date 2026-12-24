package attachmentapi_test

import (
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/testenv"
)

func init() { testenv.NewServer = daemon.NewServer }
