package mcpserver

import (
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/testenv"
)

func init() { testenv.NewServer = daemon.NewServer }
