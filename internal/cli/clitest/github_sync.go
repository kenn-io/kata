package clitest

// GitHubSyncFetcherCall records one repository lookup.
type GitHubSyncFetcherCall struct {
	Host  string
	Owner string
	Repo  string
}
