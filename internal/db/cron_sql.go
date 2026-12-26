package db

// CronEvent carries the attributed event returned by a definition transaction.
type CronEvent struct {
	IssueID                                       *int64
	IssueUID                                      *string
	ProjectID                                     int64
	ProjectUID, ProjectName, Type, Actor, Payload string
}
