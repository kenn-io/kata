package main

import (
	"go.kenn.io/kata/internal/components"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/tickticksync"
)

var newTickTickSyncDaemonRunner = func(c tickticksync.RunnerConfig) components.Runner { return tickticksync.NewRunner(c) }

func newConfiguredTickTickSyncFetcher(c config.TickTickSyncConfig) tickticksync.Fetcher {
	return tickticksync.NewClient(tickticksync.ClientConfig{TokenEnv: c.TokenEnv})
}
