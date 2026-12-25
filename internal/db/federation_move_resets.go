package db

// FederationProjectReset invalidates one local project without exposing issue
// or destination identity. It is transient publication data, not wire state.
type FederationProjectReset struct {
	ProjectID int64
	EventID   int64
}
