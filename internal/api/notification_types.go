package api

import "go.kenn.io/kata/internal/db"

// ProjectNotificationActorRequest resolves the effective notification actor
// for one readable project. Authenticated identity takes precedence over the
// optional actor fallback.
type ProjectNotificationActorRequest struct {
	ProjectID      int64  `path:"project_id"`
	RequestedActor string `query:"requested_actor"`
}

// ProjectNotificationActorResponse returns only the actor needed to select a
// notification inbox.
type ProjectNotificationActorResponse struct {
	Body struct {
		EffectiveActor string `json:"effective_actor"`
	}
}

// NotifyIssueRequest resolves comment attention recipients at the writing daemon.
type NotifyIssueRequest struct {
	ProjectTarget
	Ref  string `path:"ref" required:"true"`
	Body struct {
		Actor       string  `json:"actor,omitempty"`
		Teammate    string  `json:"teammate,omitempty"`
		To          string  `json:"to,omitempty"`
		Re          string  `json:"re,omitempty"`
		Message     string  `json:"message" required:"true"`
		Broadcast   bool    `json:"broadcast,omitzero"`
		Teammates   bool    `json:"teammates,omitzero"`
		Replace     *bool   `json:"replace,omitempty" doc:"false answers 409 notification_held instead of replacing the recipient's held request; absent means true"`
		ScheduledOn *string `json:"scheduled_on,omitempty" doc:"Set the issue schedule atomically with the request; accepts the same dates as kata schedule."`
	}
}

// NotifyIssueResponse returns the committed attention mutation and audience.
type NotifyIssueResponse struct {
	ProjectNameHeader
	Body struct {
		Issue       db.Issue  `json:"issue"`
		Event       *db.Event `json:"event,omitempty"`
		Changed     bool      `json:"changed"`
		ScheduledOn *string   `json:"scheduled_on,omitempty"`
		Recipients  []string  `json:"recipients"`
	}
}
