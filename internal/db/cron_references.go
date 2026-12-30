package db

import (
	"encoding/json/v2"
	"fmt"
	"strings"

	"go.kenn.io/kata/internal/cron"
)

// CronDefinitionReference names one version of a job or workflow definition.
type CronDefinitionReference struct {
	ProjectID        int64
	Kind, UID, Event string
}

// CronDefinitionIdentity names a job or a workflow.
type CronDefinitionIdentity struct{ Kind, UID string }

// CronReferenceIndex holds the definitions that are known while runs are checked.
// It is derived from ordinary documents inside a read/transaction. It records
// historical identity, never execution permission or current winners.
type CronReferenceIndex struct {
	owners    map[CronDefinitionIdentity]int64
	Events    map[string]CronDefinitionReference
	Documents map[CronDefinitionReference]string
}

// CronReferenceValidationError marks relationship and document failures. SQL query, scan,
// iteration and context errors retain their ordinary operational categories.
type CronReferenceValidationError struct{ cause error }

func (e *CronReferenceValidationError) Error() string { return e.cause.Error() }
func (e *CronReferenceValidationError) Unwrap() error { return e.cause }
func invalidCronReference(err error) error {
	return &CronReferenceValidationError{cause: err}
}

// NewCronReferenceIndex returns an empty index.
func NewCronReferenceIndex() *CronReferenceIndex {
	return &CronReferenceIndex{owners: map[CronDefinitionIdentity]int64{}, Events: map[string]CronDefinitionReference{}, Documents: map[CronDefinitionReference]string{}}
}

// Check reports a reference that contradicts a known definition.
func (idx *CronReferenceIndex) Check(ref CronDefinitionReference) error {
	if owner, known := idx.owners[CronDefinitionIdentity{Kind: ref.Kind, UID: ref.UID}]; known && owner != ref.ProjectID {
		return invalidCronReference(fmt.Errorf("%s definition reference belongs to another project", ref.Kind))
	}
	if actual, known := idx.Events[ref.Event]; known && actual != ref {
		return invalidCronReference(fmt.Errorf("%s definition event reference belongs to a different definition or project", ref.Kind))
	}
	return nil
}

// Add checks a reference and records it.
func (idx *CronReferenceIndex) Add(ref CronDefinitionReference) error {
	if err := idx.Check(ref); err != nil {
		return err
	}
	idx.owners[CronDefinitionIdentity{Kind: ref.Kind, UID: ref.UID}] = ref.ProjectID
	idx.Events[ref.Event] = ref
	return nil
}

// CronRunReferences returns the definitions that a run names.
func CronRunReferences(projectID int64, run CronRun) ([]CronDefinitionReference, error) {
	refs := []CronDefinitionReference{}
	for _, pair := range []struct {
		kind       string
		uid, event *string
	}{{"job", run.JobUID, run.DefinitionEventUID}, {"workflow", run.WorkflowUID, run.WorkflowDefinitionEventUID}} {
		if pair.uid == nil && pair.event == nil {
			continue
		}
		if pair.uid == nil || pair.event == nil {
			return nil, invalidCronReference(fmt.Errorf("incomplete run definition reference"))
		}
		refs = append(refs, CronDefinitionReference{ProjectID: projectID, Kind: pair.kind, UID: *pair.uid, Event: *pair.event})
	}
	return refs, nil
}

// Event records the definition or run that e carries.
// Snapshots retain the original event identity; their new envelope UID is not
// a definition version. Ordinary unrelated event UIDs cannot serve as versions.
func (idx *CronReferenceIndex) Event(projectID int64, e FoldEvent) ([]CronDefinitionReference, error) {
	if IsCronDefinitionEvent(e.Type) {
		body, value, err := ParseCronDefinitionEvent(e)
		if err != nil {
			return nil, invalidCronReference(err)
		}
		kind := "workflow"
		if strings.HasPrefix(e.Type, "cron.job.") {
			kind = "job"
		}
		ref := CronDefinitionReference{ProjectID: projectID, Kind: kind, UID: value.UID, Event: value.DefinitionEventUID}
		if err := idx.Add(ref); err != nil {
			return nil, err
		}
		if old, exists := idx.Documents[ref]; !exists || (kind == "workflow" && WorkflowDocumentHeld(string(body.Definition)) && !WorkflowDocumentHeld(old)) {
			idx.Documents[ref] = string(body.Definition)
		}
		if e.UID == value.DefinitionEventUID {
			return nil, nil
		}
	}
	if actual, exists := idx.Events[e.UID]; exists && (actual.Kind != "" || actual.ProjectID != projectID) {
		return nil, invalidCronReference(fmt.Errorf("definition version UID names an unrelated event"))
	}
	idx.Events[e.UID] = CronDefinitionReference{ProjectID: projectID}
	if e.Type != "cron.run.observed" && e.Type != "cron.run.snapshot" {
		return nil, nil
	}
	// Database ownership is the row's project_id, including ordinary project
	// moves/adoption. The original portable envelope can precede that move.
	var body CronRunObservation
	if err := json.Unmarshal(e.Payload, &body); err != nil {
		return nil, invalidCronReference(err)
	}
	e.ProjectUID = body.ProjectUID
	value, err := ParseCronRunObservation(e)
	if err != nil {
		return nil, invalidCronReference(err)
	}
	return CronRunReferences(projectID, value.CronRun)
}

// WorkflowDocumentHeld reports whether current rules cannot decode document.
// It preserves unsupported evidence regardless of event and projection read order.
func WorkflowDocumentHeld(document string) bool {
	_, err := cron.DecodeWorkflow([]byte(document))
	return err != nil
}

func validateCronImportReferences(records []ImportRecord) error {
	idx := NewCronReferenceIndex()
	runs := map[string]CronRun{}
	rememberRun := func(run CronRun) error {
		if old, exists := runs[run.UID]; exists && (old.ProjectID != run.ProjectID || !SameCronRunIdentity(old, run)) {
			return invalidCronReference(fmt.Errorf("run %s immutable identity changed in import", run.UID))
		} else if exists && CronRunStatusFinal(old.Status, run.Status) {
			return invalidCronReference(fmt.Errorf("run %s skipped status changed in import", run.UID))
		}
		runs[run.UID] = run
		return nil
	}
	refs := []CronDefinitionReference{}
	for _, record := range records {
		switch value := record.(type) {
		case *CronJobExport:
			if err := idx.Add(CronDefinitionReference{ProjectID: value.ProjectID, Kind: "job", UID: value.UID, Event: value.DefinitionEventUID}); err != nil {
				return err
			}
		case *CronWorkflowExport:
			if err := idx.Add(CronDefinitionReference{ProjectID: value.ProjectID, Kind: "workflow", UID: value.UID, Event: value.DefinitionEventUID}); err != nil {
				return err
			}
		}
	}
	for _, record := range records {
		switch value := record.(type) {
		case *EventExport:
			if value.Type == "cron.run.observed" || value.Type == "cron.run.snapshot" {
				var body CronRunObservation
				if err := json.Unmarshal(value.Payload, &body); err != nil {
					return invalidCronReference(err)
				}
				run := body.Run()
				run.ProjectID = value.ProjectID
				if err := rememberRun(run); err != nil {
					return err
				}
			}
			incoming, err := idx.Event(value.ProjectID, FoldEvent{UID: value.UID, Type: value.Type, OriginInstanceUID: value.OriginInstanceUID, HLCPhysicalMS: value.HLCPhysicalMS, HLCCounter: value.HLCCounter, Payload: value.Payload})
			if err != nil {
				return err
			}
			refs = append(refs, incoming...)
		case *CronRunExport:
			if err := rememberRun(CronRun(*value)); err != nil {
				return err
			}
			incoming, err := CronRunReferences(value.ProjectID, CronRun(*value))
			if err != nil {
				return err
			}
			refs = append(refs, incoming...)
		}
	}
	// Complete-input facts are collected before examining references. Missing
	// compacted versions remain valid, but known foreign/mismatched versions and
	// contradictory historical evidence fail before either replacement starts.
	for _, ref := range refs {
		if err := idx.Add(ref); err != nil {
			return err
		}
	}
	return nil
}
