package tui

import (
	"go.kenn.io/kata/internal/authorname"
	"go.kenn.io/kata/internal/db"
)

// The daemon supplies verified creation projections. Source labels remain
// visible for pending and legacy records without asserting accountability;
// only verified and pending records name a creation state, since legacy
// records carry no proof to report.
func creationAttributionLines(view db.AttributionView, author, teammate string, width int) []string {
	if view.Verification == "" {
		return nil
	}
	state := view.Verification
	if state != "verified" && state != "pending" {
		state = "legacy"
	}
	var fields []string
	if state != "legacy" {
		fields = append(fields, "creation: "+state)
	}
	if state == "verified" && view.AccountableActor != "" {
		fields = append(fields, "accountable: "+sanitizeForLine(authorname.Display(view.AccountableActor)))
	}
	source := view.SourceActor
	if source == "" {
		source = author
	}
	source = authorname.Display(source)
	if teammate != "" {
		source += " / " + teammate
	}
	fields = append(fields, "source: "+sanitizeForLine(source))
	var lines []string
	for _, field := range fields {
		lines = append(lines, wrapBody(field, width)...)
	}
	return lines
}
