package crondb

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
)

// Validate reads shared document/state preconditions for a job or workflow.
func (a CronSQL) Validate(ctx context.Context, in db.CronValidationInput, job bool) (db.CronValidation, error) {
	out := db.CronValidation{Name: strings.TrimSpace(in.Name), Errors: []db.CronValidationError{}, Warnings: []db.CronValidationWarning{}}
	in.UID, in.Name = strings.ToUpper(in.UID), out.Name
	if err := checkCronUID(in.UID); err != nil {
		return out, err
	}
	if job && (in.Count < 1 || in.Count > 100) {
		return out, fmt.Errorf("%w: count must be between 1 and 100", cron.ErrInvalid)
	}
	fail := func(stage string, err error) error {
		if !errors.Is(err, cron.ErrInvalid) && !errors.Is(err, db.ErrCronConflict) && !errors.Is(err, db.ErrNotFound) {
			return err
		}
		code := "validation"
		if errors.Is(err, db.ErrCronConflict) {
			code = "cron_conflict"
		}
		out.Errors = append(out.Errors, db.CronValidationError{Stage: stage, Code: code, Message: err.Error()})
		return nil
	}
	err := a.ReadTransact(ctx, func(tx *sql.Tx) error {
		if _, err := readCronProject(ctx, tx, in.ProjectID); err != nil {
			return err
		}
		readOnlyWarned := false
		// A read-only spoke answers from its replica, so the write gate warns
		// instead of refusing; the verdict stays about the definition.
		if err := a.WriteGate(ctx, tx, in.ProjectID); errors.Is(err, db.ErrFederatedReadOnly) {
			readOnlyWarned = true
			out.Warnings = append(out.Warnings, db.CronValidationWarning{Code: "read_only", Message: "project is a read-only spoke replica; saving is refused until push is enabled"})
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
		fresh := errors.Is(readErr, db.ErrNotFound)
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
		if errors.Is(err, db.ErrNotFound) && cron.IsRecurringIssueJob(old) {
			err = fmt.Errorf("parent issue %s: %w", old.Issue.ParentUID, err)
		}
		if err != nil {
			return fail("ownership", err)
		}
		native := cron.IsRecurringIssueJob(definition)
		if native && !cron.IsRecurringIssueJob(old) {
			parent, _, err = a.recurringParent(ctx, tx, in.ProjectID, definition.Issue.ParentUID, false)
			if err != nil && !errors.Is(err, db.ErrNotFound) {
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
				if role == db.FederationRoleSpoke {
					out.Warnings = append(out.Warnings, db.CronValidationWarning{Code: "hub_owned", Message: "native recurring writes are committed by the owning hub"})
				} else if !readOnlyWarned {
					out.Warnings = append(out.Warnings, db.CronValidationWarning{Code: "read_only", Message: "federation binding is disabled; saving native recurring jobs is refused"})
				}
			}
			if parent.Status == "closed" {
				out.Warnings = append(out.Warnings, db.CronValidationWarning{Code: "parent_closed", Message: "parent is closed; preview assumes it is open"})
			}
		}
		if !definition.Enabled {
			out.Warnings = append(out.Warnings, db.CronValidationWarning{Code: "paused", Message: "job is paused; preview assumes it is enabled"})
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
	if !fresh && current.DeletedAt == nil && db.IsDisableOnlyCronJobUpdate(current.Name, name, old, definition) {
		return nil
	}
	if err := cron.ValidateJobInputEligibility(definition); err != nil {
		return err
	}
	var options []byte
	if definition.Action.WorkflowUID != "" && cron.HasFixedInputs(definition.Options) {
		row, err := scanCron(tx.QueryRowContext(ctx, "SELECT "+cronDefinitionColumns+" FROM cron_workflows WHERE project_id=$1 AND uid=$2", projectID, strings.ToUpper(definition.Action.WorkflowUID)))
		if err != nil && !errors.Is(err, db.ErrNotFound) {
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
