package db

import (
	"encoding/json/jsontext"
	"time"
)

// CronVersionList selects retained local history for one definition.
type CronVersionList struct {
	ProjectID      int64
	UID            string
	Limit          int
	BeforeEventUID string
}

// CronDefinitionVersion retains an edit's document and original clock. A
// baseline has no known edit actor; its envelope actor created the snapshot.
type CronDefinitionVersion struct {
	EventUID      string            `json:"event_uid"`
	Operation     string            `json:"operation"`
	Actor         *string           `json:"actor"`
	DefinitionHLC CronDefinitionHLC `json:"definition_hlc"`
	Name          string            `json:"name"`
	Definition    jsontext.Value    `json:"definition"`
	UpdatedAt     time.Time         `json:"updated_at"`
	DeletedAt     *time.Time        `json:"deleted_at,omitempty"`
	Current       bool              `json:"current"`
}

// CronVersionPage is a live page; concurrent imports may change later pages.
type CronVersionPage struct {
	Versions           []CronDefinitionVersion `json:"versions"`
	NextBeforeEventUID string                  `json:"next_before_event_uid,omitempty"`
	SkippedEventUIDs   []string                `json:"skipped_event_uids,omitempty"`
}
