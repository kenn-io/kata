package synccmd

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/textsafe"
	"go.kenn.io/kata/pkg/client/generated"
)

func issueSyncPrintBinding(w io.Writer, raw []byte, provider, action string) error {
	if provider == "github" {
		return githubSyncPrintBindingBody(w, raw, action)
	}
	if cli.CurrentOutputMode() == cli.OutputJSON {
		return cli.EmitJSON(w, jsontext.Value(raw))
	}
	var body generated.IssueSyncBody
	if err := json.Unmarshal(raw, &body); err != nil {
		return err
	}
	return issueSyncPrintStatus(w, provider, action, body.Status, body.Binding)
}

func issueSyncPrintOnce(w io.Writer, raw []byte, provider string) error {
	if provider == "github" {
		return githubSyncPrintOnceBody(w, raw)
	}
	if cli.CurrentOutputMode() == cli.OutputJSON {
		return cli.EmitJSON(w, jsontext.Value(raw))
	}
	var body generated.RunIssueSyncOnceResponseBody
	if err := json.Unmarshal(raw, &body); err != nil {
		return err
	}
	if cli.CurrentOutputMode() == cli.OutputAgent {
		return issueSyncPrintStatus(w, provider, "once", body.Status, &body.Binding, body.StatusUpdated)
	}
	_, err := fmt.Fprintf(w, "%s sync ran: created=%d updated=%d unchanged=%d status_updated=%d\n", issueSyncLabel(provider), body.Import.Created, body.Import.Updated, body.Import.Unchanged, body.StatusUpdated)
	if err == nil && body.Status.LastError != nil && *body.Status.LastError != "" {
		_, err = fmt.Fprintf(w, "Warning: %s\n", textsafe.Block(*body.Status.LastError))
	}
	return err
}

func issueSyncPrintStatus(w io.Writer, provider, action string, status generated.IssueSyncStatusOut, binding *generated.IssueSyncBindingOut, statusUpdated ...int64) error {
	// Buffer once so write failures cannot be lost among optional detail fields.
	var out strings.Builder
	agent := cli.CurrentOutputMode() == cli.OutputAgent
	if agent {
		fmt.Fprintf(&out, "OK %s-sync action=%s state=%s enabled=%t", provider, cli.AgentValue(action), cli.AgentValue(status.State), status.Enabled)
		fmt.Fprintf(&out, " status_sync=%s pending_count=%d", cli.AgentValue(issueStatusSyncDisplayMode(status.StatusSync)), status.PendingCount)
	} else {
		label := status.State
		if action != "status" {
			label = action
		}
		fmt.Fprintf(&out, "%s sync %s\nStatus sync: %s\nPending status changes: %d\n", issueSyncLabel(provider), textsafe.Line(label), textsafe.Line(issueStatusSyncDisplayMode(status.StatusSync)), status.PendingCount)
	}
	if pending := status.PendingPublication; pending != nil {
		if agent {
			fmt.Fprintf(&out, " publication_attempt=%s publication_issue=%s publication_phase=%s publication_provider=%s", cli.AgentValue(pending.AttemptUID), cli.AgentValue(pending.IssueUID), cli.AgentValue(pending.Phase), cli.AgentValue(pending.Provider))
		} else {
			fmt.Fprintf(&out, "Pending publication: %s (%s), issue %s, provider %s\n", textsafe.Line(pending.AttemptUID), textsafe.Line(pending.Phase), textsafe.Line(pending.IssueUID), textsafe.Line(pending.Provider))
		}
	}
	if binding != nil {
		if agent {
			fmt.Fprintf(&out, " source=%s interval_seconds=%d", cli.AgentValue(binding.DisplayName), binding.IntervalSeconds)
		} else {
			fmt.Fprintf(&out, "Source: %s\nInterval: %ds\n", textsafe.Line(binding.DisplayName), binding.IntervalSeconds)
		}
		fields := []struct{ key, label string }{{"data_source_id", "Data source"}, {"database_id", "Database"}, {"title_property_id", "Title property"}, {"status_property_id", "Status property"}, {"assignee_property_id", "Assignee property"}, {"done_status_ids", "Completed options"}, {"complete_group_id", "Complete group"}, {"todo_group_id", "To-do group"}, {"closed_status_id", "Closed target"}, {"open_status_id", "Open target"}, {"since", "Since"}, {"title_prefix", "Title prefix"}}
		if provider == "plane" {
			fields = []struct{ key, label string }{{"api_origin", "API origin"}, {"web_origin", "Web origin"}, {"workspace", "Workspace"}, {"project_id", "Plane project"}, {"closed_state_id", "Closed target"}, {"open_state_id", "Open target"}, {"since", "Since"}, {"title_prefix", "Title prefix"}}
		}
		if provider == "linear" {
			fields = []struct{ key, label string }{{"workspace_id", "Workspace"}, {"team_id", "Team"}, {"project_id", "Linear project"}, {"closed_state_id", "Closed target"}, {"open_state_id", "Open target"}, {"since", "Since"}, {"title_prefix", "Title prefix"}}
		}
		if provider == "gitlab" {
			fields = []struct{ key, label string }{{"host", "Host"}, {"project_path", "GitLab project"}, {"project_id", "Project ID"}, {"since", "Since"}, {"title_prefix", "Title prefix"}}
		}
		if provider == "ticktick" {
			fields = []struct{ key, label string }{{"project_id", "TickTick project"}, {"title_prefix", "Title prefix"}}
		}
		if provider == "twenty" {
			fields = []struct{ key, label string }{{"api_origin", "API origin"}, {"web_origin", "Web origin"}, {"workspace_id", "Workspace"}, {"closed_status", "Closed target"}, {"open_status", "Open target"}, {"open_statuses", "Open statuses"}, {"since", "Since"}, {"title_prefix", "Title prefix"}}
		}
		if provider == "todoist" {
			fields = []struct{ key, label string }{{"api_origin", "API origin"}, {"account_id", "Todoist account"}, {"project_id", "Todoist project"}, {"history_since", "History since"}, {"title_prefix", "Title prefix"}}
		}
		if provider == "apple-reminders" {
			fields = []struct{ key, label string }{{"list_id", "Reminders list ID"}, {"list_name", "Reminders list name"}, {"since", "Since"}, {"title_prefix", "Title prefix"}}
		}
		for _, field := range fields {
			value := issueSyncConfigValue(binding.Config, field.key)
			defaultGroupKey := ""
			switch field.key {
			case "closed_status_id":
				defaultGroupKey = "complete_group_id"
			case "open_status_id":
				defaultGroupKey = "todo_group_id"
			}
			if value == "" && defaultGroupKey != "" && issueSyncConfigValue(binding.Config, defaultGroupKey) != "" {
				value = "live group default"
			}
			if value == "" {
				continue
			}
			if agent {
				fmt.Fprintf(&out, " %s=%s", field.key, cli.AgentValue(value))
			} else {
				fmt.Fprintf(&out, "%s: %s\n", field.label, textsafe.Line(value))
			}
		}
	}
	for _, field := range []struct {
		key, label string
		value      *time.Time
	}{{"sync_started_at", "Started", status.SyncStartedAt}, {"last_attempt_at", "Last attempt", status.LastAttemptAt}, {"last_success_at", "Last success", status.LastSuccessAt}, {"last_error_at", "Last error at", status.LastErrorAt}} {
		if field.value == nil {
			continue
		}
		value := field.value.UTC().Format(time.RFC3339Nano)
		if agent {
			fmt.Fprintf(&out, " %s=%s", field.key, value)
		} else {
			fmt.Fprintf(&out, "%s: %s\n", field.label, value)
		}
	}
	if p := status.Progress; p != nil {
		if agent {
			fmt.Fprintf(&out, " phase=%s completed=%d total=%d progress_updated_at=%s", cli.AgentValue(p.Phase), p.Completed, p.Total, p.UpdatedAt.UTC().Format(time.RFC3339Nano))
		} else {
			counts := fmt.Sprintf("%d completed (total unknown)", p.Completed)
			if p.Total > 0 {
				counts = fmt.Sprintf("%d/%d completed", p.Completed, p.Total)
			}
			fmt.Fprintf(&out, "Progress: %s — %s; updated %s\n", textsafe.Line(p.Phase), counts, p.UpdatedAt.UTC().Format(time.RFC3339Nano))
		}
	}
	if agent {
		fmt.Fprintf(&out, " last_created=%d last_updated=%d last_unchanged=%d", status.LastCreated, status.LastUpdated, status.LastUnchanged)
	} else if status.LastSuccessAt != nil {
		fmt.Fprintf(&out, "Last successful run: created=%d updated=%d unchanged=%d\n", status.LastCreated, status.LastUpdated, status.LastUnchanged)
	} else {
		out.WriteString("No successful run yet\n")
	}
	if status.LastError != nil && *status.LastError != "" {
		if agent {
			fmt.Fprintf(&out, " last_error=%s", cli.AgentValue(*status.LastError))
		} else {
			fmt.Fprintf(&out, "Last error: %s\n", textsafe.Line(*status.LastError))
		}
	}
	if agent {
		if len(statusUpdated) > 0 {
			fmt.Fprintf(&out, " status_updated=%d", statusUpdated[0])
		}
		out.WriteByte('\n')
	}
	_, err := io.WriteString(w, out.String())
	return err
}

func issueSyncConfigValue(config map[string]any, key string) string {
	if key == "title_prefix" {
		value, ok := config[key].(bool)
		return strconv.FormatBool(!ok || value)
	}
	if value, ok := config[key].(string); ok {
		return value
	}
	if value, ok := config[key].(float64); ok {
		return strconv.FormatFloat(value, 'f', -1, 64)
	}
	if values, ok := config[key].([]any); ok {
		var labels []string
		for _, value := range values {
			if label, ok := value.(string); ok {
				labels = append(labels, label)
			}
		}
		return strings.Join(labels, ",")
	}
	return ""
}
