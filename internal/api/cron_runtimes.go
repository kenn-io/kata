package api

import "go.kenn.io/kata/internal/cron"

// BeatCronRuntimeBody is an attributed, non-durable adapter advertisement.
type BeatCronRuntimeBody struct {
	Actor string `json:"actor,omitempty"`
	cron.RuntimeBeat
}

// CronRuntimeRequest scopes a stable runtime installation UID to its project.
type CronRuntimeRequest struct {
	CronProjectRequest
	RuntimeUID string `path:"runtime_uid"`
}

// BeatCronRuntimeRequest replaces the current advertisement for one runtime.
type BeatCronRuntimeRequest struct {
	CronRuntimeRequest
	Body    BeatCronRuntimeBody
	RawBody []byte
}

// BeatCronRuntimeResponse reports the accepted local advertisement.
type BeatCronRuntimeResponse struct {
	Body struct {
		Runtime cron.Runtime `json:"runtime"`
	}
}

// CronRuntimesResponse contains local observations and advisory warnings.
type CronRuntimesResponse struct{ Body cron.RuntimeInventory }
