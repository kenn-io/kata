package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"

	"go.kenn.io/kata/internal/cron"
)

// cronResponsibilityResponse is a CLI presentation projection, not a change to
// stored definitions or REST responses. Raw values retain unknown fields and
// exact option numbers. It uses only evidence in this response, never history.
// A response with any part this build cannot classify, such as a newer
// definition version or a record that already has responsibility, is returned
// unchanged.
func cronResponsibilityResponse(raw []byte, resource string, list bool) []byte {
	if projected, ok := cronProjectResponsibility(raw, resource, list); ok {
		return projected
	}
	return raw
}

func cronProjectResponsibility(raw []byte, resource string, list bool) ([]byte, bool) {
	var body map[string]jsontext.Value
	if json.Unmarshal(raw, &body) != nil || body == nil {
		return nil, false
	}
	key := resource
	if list {
		key += "s"
	}
	if list {
		var records []jsontext.Value
		if json.Unmarshal(body[key], &records) != nil || records == nil {
			return nil, false
		}
		for i, record := range records {
			projected, ok := cronRecordResponsibility(record, resource)
			if !ok {
				return nil, false
			}
			records[i] = projected
		}
		value, err := json.Marshal(records)
		if err != nil {
			return nil, false
		}
		body[key] = value
	} else {
		value, ok := cronRecordResponsibility(body[key], resource)
		if !ok {
			return nil, false
		}
		body[key] = value
	}
	out, err := json.Marshal(body)
	return out, err == nil
}

func cronRecordResponsibility(raw jsontext.Value, resource string) (jsontext.Value, bool) {
	var fields map[string]jsontext.Value
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return nil, false
	}
	if _, taken := fields["responsibility"]; taken {
		return nil, false
	}
	var responsibility cron.Responsibility
	switch resource {
	case "run":
		var run struct {
			Actor         *string `json:"actor"`
			ExecutorLabel *string `json:"executor_label"`
		}
		if json.Unmarshal(raw, &run) != nil || run.Actor == nil {
			return nil, false
		}
		responsibility = cron.RunResponsibility(*run.Actor, run.ExecutorLabel)
	case "job":
		var definition cron.JobDefinition
		if json.Unmarshal(fields["definition"], &definition) != nil {
			return nil, false
		}
		var ok bool
		responsibility, ok = cronDefinitionResponsibility(definition.Version, definition.Options, cron.IsRecurringIssueJob(definition))
		if !ok {
			return nil, false
		}
	case "workflow":
		var definition cron.WorkflowDefinition
		if json.Unmarshal(fields["definition"], &definition) != nil {
			return nil, false
		}
		var ok bool
		responsibility, ok = cronDefinitionResponsibility(definition.Version, definition.Options, false)
		if !ok {
			return nil, false
		}
	default:
		return nil, false
	}
	value, err := json.Marshal(responsibility)
	if err != nil {
		return nil, false
	}
	fields["responsibility"] = value
	out, err := json.Marshal(fields)
	return out, err == nil
}

// cronDefinitionResponsibility reads the two preference keys from options.
// Options that are not an object supply no preference.
func cronDefinitionResponsibility(version int, options jsontext.Value, native bool) (cron.Responsibility, bool) {
	var preferences struct {
		Adapter  any `json:"adapter"`
		Executor any `json:"executor"`
	}
	_ = json.Unmarshal(options, &preferences)
	return cron.DefinitionResponsibility(int64(version), preferences.Adapter, preferences.Executor, native)
}
