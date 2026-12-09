package cron

import "strings"

// Responsibility separates configured preferences from reported execution
// evidence. Unknown assignment does not mean that no runtime exists.
type Responsibility struct {
	Actor         *string `json:"actor"`
	Runtime       *string `json:"runtime"`
	RuntimeStatus string  `json:"runtime_status"`
	Adapter       *string `json:"adapter"`
	Executor      *string `json:"executor"`
}

// DefinitionResponsibility classifies a version 1 definition from its
// options.adapter and options.executor values. It never treats creator
// provenance or opaque options as an execution assignment, and native jobs
// identify a mechanism, not a host. ok is false for any other version: this
// build does not know what that document means, so it infers nothing.
func DefinitionResponsibility(version int64, adapter, executor any, native bool) (r Responsibility, ok bool) {
	if !supportedVersion(version) {
		return Responsibility{}, false
	}
	r = Responsibility{RuntimeStatus: "unknown", Adapter: preference(adapter), Executor: preference(executor)}
	if native {
		r.Runtime, r.RuntimeStatus = new("owning daemon"), "daemon"
	}
	return r, true
}

func preference(value any) *string {
	text, ok := value.(string)
	if !ok || strings.TrimSpace(text) == "" {
		return nil
	}
	return &text
}

// RunResponsibility preserves self-reported labels without certifying runtime
// identity or assigning that runtime any future work.
func RunResponsibility(actor string, executorLabel *string) Responsibility {
	r := Responsibility{Actor: &actor, RuntimeStatus: "unreported"}
	if executorLabel != nil && strings.TrimSpace(*executorLabel) != "" {
		r.Runtime, r.RuntimeStatus = executorLabel, "reported"
	}
	return r
}
