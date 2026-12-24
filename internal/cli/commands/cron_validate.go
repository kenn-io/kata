package commands

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func (o *cronCLIOptions) validationRequestBody(cmd *cobra.Command) ([]byte, error) {
	raw, err := o.readRequest(cmd)
	if err != nil {
		return nil, err
	}
	fields, err := api.DecodeCronValidationEnvelope(raw)
	if err != nil {
		return nil, cronCLIValidation(err.Error())
	}
	if err := mergeCronUID(fields, "uid", &o.identity); err != nil {
		return nil, err
	}
	if err := mergeCronUID(fields, "expected_event_uid", &o.expectedEventUID); err != nil {
		return nil, err
	}
	if def, ok := fields["definition"]; ok {
		normalized, err := normalizeCLICronDefinition(def, o.resource == "job")
		if err != nil {
			return nil, err
		}
		fields["definition"] = normalized
	}
	return json.Marshal(fields)
}

// normalizeCLICronDefinition mirrors the typed Go decoding used by
// `kata cron job|workflow create --file`: missing or null `enabled` defaults
// to false, and optional null `options` or step `after` members are omitted,
// while malformed documents pass through untouched for daemon-staged errors.
func normalizeCLICronDefinition(raw jsontext.Value, job bool) (jsontext.Value, error) {
	var members map[string]jsontext.Value
	if err := json.Unmarshal(raw, &members); err != nil || members == nil {
		return raw, nil
	}
	changed := false
	if job && (members["enabled"] == nil || members["enabled"].Kind() == 'n') {
		members["enabled"] = jsontext.Value(`false`)
		changed = true
	}
	if opt, ok := members["options"]; ok && opt.Kind() == 'n' {
		delete(members, "options")
		changed = true
	}
	if !job && members["steps"].Kind() == '[' {
		var steps []jsontext.Value
		if err := json.Unmarshal(members["steps"], &steps); err == nil {
			stepsChanged := false
			for i, stepRaw := range steps {
				if stepRaw.Kind() != '{' {
					continue
				}
				var step map[string]jsontext.Value
				if err := json.Unmarshal(stepRaw, &step); err != nil || step == nil {
					continue
				}
				stepChanged := false
				for _, key := range []string{"options", "after"} {
					if v, ok := step[key]; ok && v.Kind() == 'n' {
						delete(step, key)
						stepChanged = true
					}
				}
				if stepChanged {
					encoded, err := json.Marshal(step)
					if err != nil {
						return nil, err
					}
					steps[i] = encoded
					stepsChanged = true
				}
			}
			if stepsChanged {
				encoded, err := json.Marshal(steps)
				if err != nil {
					return nil, err
				}
				members["steps"] = encoded
				changed = true
			}
		}
	}
	if !changed {
		return raw, nil
	}
	return json.Marshal(members)
}

func (o cronCLIOptions) callValidate(a cli.DaemonAPI, c *kataclient.Client, projectID int64, raw []byte) ([]byte, error) {
	if err := cli.RequireDaemonAPIVersion(a.Ctx, a.Client, a.BaseURL, cli.APIVersionCronValidate, "cron validation"); err != nil {
		return nil, err
	}
	var body generated.CronValidationBody
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, err
	}
	if o.resource == "job" {
		count := int64(o.count)
		response, err := c.ValidateCronJobWithResponse(a.Ctx, &generated.ValidateCronJobRequestOptions{PathParams: &generated.ValidateCronJobPath{ProjectID: projectID}, Query: &generated.ValidateCronJobQuery{Count: &count, From: &o.from}, Body: &body})
		if response == nil {
			return nil, cli.ExternalCLITransportError(response, err)
		}
		return cli.CronCLIResponse(response.StatusCode, response.Body, err)
	}
	response, err := c.ValidateCronWorkflowWithResponse(a.Ctx, &generated.ValidateCronWorkflowRequestOptions{PathParams: &generated.ValidateCronWorkflowPath{ProjectID: projectID}, Body: &body})
	if response == nil {
		return nil, cli.ExternalCLITransportError(response, err)
	}
	return cli.CronCLIResponse(response.StatusCode, response.Body, err)
}

func emitCronValidation(cmd *cobra.Command, raw []byte, job, parentIncompatible bool) error {
	var out struct {
		Valid      *bool          `json:"valid"`
		Definition jsontext.Value `json:"definition"`
	}
	var result generated.CronValidationResult
	for _, destination := range []any{&out, &result} {
		if err := json.Unmarshal(raw, destination); err != nil {
			return fmt.Errorf("decode cron validation response: %w", err)
		}
	}
	if out.Valid == nil || len(out.Definition) == 0 || (*out.Valid && len(result.Errors) > 0) || (!*out.Valid && len(result.Errors) == 0) {
		return fmt.Errorf("incomplete cron validation response")
	}
	if err := result.Validate(); err != nil {
		return fmt.Errorf("invalid cron validation response: %w", err)
	}
	if *out.Valid && (out.Definition.Kind() != '{' || (job && result.Schedule == nil)) {
		return fmt.Errorf("incomplete cron validation response")
	}
	if *out.Valid && parentIncompatible {
		return emitCronParentValidationError(cmd, result)
	}
	if err := cli.EmitJSON(cmd.OutOrStdout(), jsontext.Value(raw)); err != nil {
		return err
	}
	if !*out.Valid {
		return cronCLIValidation("cron definition is invalid")
	}
	return nil
}

func emitCronParentValidationError(cmd *cobra.Command, result generated.CronValidationResult) error {
	result.Valid, result.Schedule = false, nil
	result.Errors = []generated.CronValidationError{{Stage: "request", Code: "validation", Message: cronParentIssueRequired}}
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	if err := cli.EmitJSON(cmd.OutOrStdout(), jsontext.Value(raw)); err != nil {
		return err
	}
	return cronCLIValidation(cronParentIssueRequired)
}
