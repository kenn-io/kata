package crondb

import (
	"encoding/json/jsontext"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
)

// ReconcileOwnerCronWorkflowReplay prevents a retained held event from
// reviving an older runnable projection after a full owner restore. Call only
// after validating the original records; project merges retain their policy.
func ReconcileOwnerCronWorkflowReplay(records []db.ImportRecord) []db.ImportRecord {
	projects := make(map[int64]string)
	for _, record := range records {
		if project, ok := record.(*db.ProjectExport); ok {
			projects[project.ID] = project.UID
		}
	}
	type key struct{ project, workflow string }
	type winner struct {
		value    db.CronDefinition
		document jsontext.Value
	}
	winners := make(map[key]winner)
	for _, record := range records {
		event, ok := record.(*db.EventExport)
		if !ok || !db.WorkflowDefinitionEvent(event.Type) {
			continue
		}
		projectUID := projects[event.ProjectID]
		in, value, err := db.ParseCronDefinitionEvent(db.FoldEvent{UID: event.UID, ProjectUID: projectUID, OriginInstanceUID: event.OriginInstanceUID, HLCPhysicalMS: event.HLCPhysicalMS, HLCCounter: event.HLCCounter, Payload: event.Payload, Type: event.Type})
		if err != nil {
			continue
		} // Original input has already been validated.
		k := key{projectUID, in.UID}
		current, exists := winners[k]
		if !exists || retainedWorkflowRevisionWins(value, in.Definition, current.value, current.document) {
			winners[k] = winner{value: value, document: in.Definition}
		}
	}
	result := make([]db.ImportRecord, 0, len(records))
	for _, record := range records {
		row, ok := record.(*db.CronWorkflowExport)
		if !ok {
			result = append(result, record)
			continue
		}
		latest, exists := winners[key{projects[row.ProjectID], row.UID}]
		order := db.CompareClock(db.CronDefinitionClock(latest.value), db.CronDefinitionClock(row.CronDefinition))
		if !exists || order < 0 {
			result = append(result, record)
			continue
		}
		definition, err := cron.DecodeHistoricalWorkflow(latest.document)
		if err != nil || definition.Version != 1 {
			continue
		}
		held := db.WorkflowDocumentHeld(string(latest.document))
		if order == 0 && (!held || sameRetainedDocument(row.RawDefinition, latest.document)) {
			result = append(result, record)
			continue
		}
		replacement := *row
		replacement.CronDefinition, replacement.Author = latest.value, row.Author
		replacement.ID, replacement.ProjectID, replacement.Revision = row.ID, row.ProjectID, row.Revision
		replacement.Definition, replacement.RawDefinition = definition, nil
		if held {
			replacement.RawDefinition = append(jsontext.Value(nil), latest.document...)
		}
		result = append(result, &replacement)
	}
	return result
}

// retainedWorkflowRevisionWins reports whether a retained workflow revision
// replaces the current winner for the same workflow. Tied evidence names one
// revision; an unsupported original outranks its normalized snapshot in any order.
func retainedWorkflowRevisionWins(candidate db.CronDefinition, document jsontext.Value, current db.CronDefinition, currentDocument jsontext.Value) bool {
	order := db.CompareClock(db.CronDefinitionClock(candidate), db.CronDefinitionClock(current))
	return order > 0 || (order == 0 && db.WorkflowDocumentHeld(string(document)) && !db.WorkflowDocumentHeld(string(currentDocument)))
}

func sameRetainedDocument(a, b jsontext.Value) bool {
	a, b = append(jsontext.Value(nil), a...), append(jsontext.Value(nil), b...)
	return len(a) != 0 && a.Canonicalize() == nil && b.Canonicalize() == nil && string(a) == string(b)
}
