package db

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"time"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/metadata"
)

// IsDisableOnlyCronJobUpdate reports whether a replacement only disables a
// live job without changing its name or any other definition field. Both the
// save handler and preflight validation share this exemption so operators can
// pause a job whose pinned inputs a workflow edit has since invalidated.
func IsDisableOnlyCronJobUpdate(currentName, nextName string, currentDef, nextDef cron.JobDefinition) bool {
	if nextDef.Enabled || currentName != strings.TrimSpace(nextName) {
		return false
	}
	previous := currentDef
	previous.Enabled = false
	before, beforeErr := json.Marshal(previous)
	after, afterErr := json.Marshal(nextDef)
	return beforeErr == nil && afterErr == nil && bytes.Equal(metadata.NormalizeJSON(before), metadata.NormalizeJSON(after))
}

// CronValidationInput describes an unsaved create or replacement candidate.
type CronValidationInput struct {
	ProjectID                   int64
	UID, ExpectedEventUID, Name string
	Raw                         []byte
	From                        time.Time
	Count                       int
}

// CronValidationError identifies the first failed stage of a preflight.
type CronValidationError struct {
	Stage              string `json:"stage"`
	Code               string `json:"code"`
	Message            string `json:"message"`
	DefinitionEventUID string `json:"definition_event_uid,omitempty"`
}

// CronValidationWarning explains a limitation of the hypothetical preview.
type CronValidationWarning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// CronValidation contains normalization and state checks, never a saved revision.
type CronValidation struct {
	Valid      bool                    `json:"valid"`
	Name       string                  `json:"name"`
	Definition jsontext.Value          `json:"definition"`
	Errors     []CronValidationError   `json:"errors"`
	Warnings   []CronValidationWarning `json:"warnings"`
	Schedule   *cron.SchedulePreview   `json:"schedule,omitempty"`
}
