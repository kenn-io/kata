package db

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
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

// Validate reads shared document/state preconditions for a job or workflow.
func (a CronSQL) Validate(ctx context.Context, in CronValidationInput, job bool) (CronValidation, error) {
	out := CronValidation{Name: strings.TrimSpace(in.Name), Errors: []CronValidationError{}, Warnings: []CronValidationWarning{}}
	in.UID, in.Name = strings.ToUpper(in.UID), out.Name
	if err := checkCronUID(in.UID); err != nil {
		return out, err
	}
	if job && (in.Count < 1 || in.Count > 100) {
		return out, fmt.Errorf("%w: count must be between 1 and 100", cron.ErrInvalid)
	}
	fail := func(stage string, err error) error {
		if !errors.Is(err, cron.ErrInvalid) && !errors.Is(err, ErrCronConflict) && !errors.Is(err, ErrNotFound) {
			return err
		}
		code := "validation"
		if errors.Is(err, ErrCronConflict) {
			code = "cron_conflict"
		}
		out.Errors = append(out.Errors, CronValidationError{Stage: stage, Code: code, Message: err.Error()})
		return nil
	}
	err := a.ReadTransact(ctx, func(tx *sql.Tx) error {
		if _, err := readCronProject(ctx, tx, in.ProjectID); err != nil {
			return err
		}
		readOnlyWarned := false
		// A read-only spoke answers from its replica, so the write gate warns
		// instead of refusing; the verdict stays about the definition.
		if err := a.WriteGate(ReadOnlyGate(ctx), tx, in.ProjectID); errors.Is(err, ErrFederatedReadOnly) {
			readOnlyWarned = true
			out.Warnings = append(out.Warnings, CronValidationWarning{Code: "read_only", Message: "project is a read-only spoke replica; saving is refused until push is enabled"})
		} else if err != nil {
			return err
		}
		if !validCronName(out.Name) {
			return fail("request", fmt.Errorf("%w: name required (maximum 256 bytes)", cron.ErrInvalid))
		}
		req := cronPutRequest{job: job, id: in.UID, projectID: in.ProjectID, expected: in.ExpectedEventUID}
		var err error
		var definition cron.JobDefinition
		var workflow cron.WorkflowDefinition
		if job {
			definition, out.Definition, err = cron.Normalize(in.Raw, cron.DecodeJobRequest)
			req.definition = definition
		} else {
			workflow, out.Definition, err = cron.Normalize(in.Raw, cron.DecodeWorkflowRequest)
			req.definition = workflow
		}
		if err != nil {
			return fail("document", err)
		}
		if job {
			// The create route requires `enabled`; the decoded default of false must not hide its absence.
			var members map[string]jsontext.Value
			if err := json.Unmarshal(in.Raw, &members); err == nil {
				if enabled, ok := members["enabled"]; !ok || enabled.Kind() == 'n' {
					return fail("document", fmt.Errorf("%w: enabled is required", cron.ErrInvalid))
				}
			}
		}
		// Look up globally to detect collisions, but never expose another project's revision.
		current, readErr := scanCron(tx.QueryRowContext(ctx, "SELECT "+cronDefinitionColumns+" FROM "+cronTable(job)+" WHERE uid=$1", in.UID))
		fresh := errors.Is(readErr, ErrNotFound)
		if readErr != nil && !fresh {
			return readErr
		}
		if err := checkCronPutState(req, current, fresh); err != nil {
			if err := fail("revision", err); err != nil {
				return err
			}
			if !fresh && current.ProjectID == in.ProjectID {
				out.Errors[0].DefinitionEventUID = current.DefinitionEventUID
			}
			return nil
		}
		if !job {
			if err := cron.ValidateWorkflowInputs(workflow.Options); err != nil {
				return fail("inputs", err)
			}
			out.Valid = true
			return nil
		}
		var old cron.JobDefinition
		if !fresh {
			old, err = cron.DecodeJob(current.document)
			if err != nil {
				return fail("ownership", err)
			}
		}
		progress, parent, err := a.recurringOwnership(ctx, tx, req, old, false)
		if errors.Is(err, ErrNotFound) && cron.IsRecurringIssueJob(old) {
			err = fmt.Errorf("parent issue %s: %w", old.Issue.ParentUID, err)
		}
		if err != nil {
			return fail("ownership", err)
		}
		native := cron.IsRecurringIssueJob(definition)
		if native && !cron.IsRecurringIssueJob(old) {
			parent, _, err = a.recurringParent(ctx, tx, in.ProjectID, definition.Issue.ParentUID, false)
			if err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
			if err == nil {
				if err := checkRecurringInitialization(parent, in.UID); err != nil {
					return fail("ownership", err)
				}
			}
		}
		if err := a.checkCronJobDependenciesTx(ctx, tx, in.ProjectID, current, old, definition); err != nil {
			return fail("dependencies", err)
		}
		if err := a.checkCronJobInputsTx(ctx, tx, in.ProjectID, out.Name, current, fresh, old, definition); err != nil {
			return fail("inputs", err)
		}
		if native {
			authority, role, err := recurringAuthority(ctx, tx, in.ProjectID)
			if err != nil {
				return err
			}
			if !authority {
				if role == FederationRoleSpoke {
					out.Warnings = append(out.Warnings, CronValidationWarning{Code: "hub_owned", Message: "native recurring writes are committed by the owning hub"})
				} else if !readOnlyWarned {
					out.Warnings = append(out.Warnings, CronValidationWarning{Code: "read_only", Message: "federation binding is disabled; saving native recurring jobs is refused"})
				}
			}
			if parent.Status == "closed" {
				out.Warnings = append(out.Warnings, CronValidationWarning{Code: "parent_closed", Message: "parent is closed; preview assumes it is open"})
			}
		}
		if !definition.Enabled {
			out.Warnings = append(out.Warnings, CronValidationWarning{Code: "paused", Message: "job is paused; preview assumes it is enabled"})
		}
		schedule, err := cron.PreviewSchedule(definition, progress, in.From, in.Count)
		if err != nil {
			return err
		}
		if schedule.Basis == "stored_progress" || schedule.Basis == "fresh_anchor" || schedule.Basis == "adapter_trigger" {
			collisions, err := a.validateCollisions(ctx, tx, in, definition, progress)
			if err != nil {
				return err
			}
			schedule.Collisions = &collisions
		}
		out.Valid, out.Schedule = true, &schedule
		return nil
	})
	return out, err
}

func (a CronSQL) checkCronJobInputsTx(ctx context.Context, tx *sql.Tx, projectID int64, name string, current cronRow, fresh bool, old, definition cron.JobDefinition) error {
	if !fresh && current.DeletedAt == nil && IsDisableOnlyCronJobUpdate(current.Name, name, old, definition) {
		return nil
	}
	if err := cron.ValidateJobInputEligibility(definition); err != nil {
		return err
	}
	var options []byte
	if definition.Action.WorkflowUID != "" && cron.HasFixedInputs(definition.Options) {
		row, err := scanCron(tx.QueryRowContext(ctx, "SELECT "+cronDefinitionColumns+" FROM cron_workflows WHERE project_id=$1 AND uid=$2", projectID, strings.ToUpper(definition.Action.WorkflowUID)))
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if err == nil && row.DeletedAt == nil {
			workflow, err := workflowFromRow(row)
			if err != nil {
				return err
			}
			options = workflow.Definition.Options
			if options == nil {
				options = []byte(`{}`)
			}
		}
	}
	return cron.ValidateInputs(definition.Options, definition.Action.WorkflowUID, options)
}
