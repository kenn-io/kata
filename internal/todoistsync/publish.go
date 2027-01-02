package todoistsync

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"uuid"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

type todoistPublishSession struct {
	session *clientSession
	config  Config
}

// todoistCommand is one write command of Todoist's Sync API.
type todoistCommand struct {
	Type   string         `json:"type"`
	UUID   uuid.UUID      `json:"uuid"`
	TempID uuid.UUID      `json:"temp_id"`
	Args   todoistItemAdd `json:"args"`
}

type todoistItemAdd struct {
	Content         string `json:"content"`
	Description     string `json:"description"`
	ProjectID       string `json:"project_id"`
	AutoParseLabels bool   `json:"auto_parse_labels"`
}

// OpenPublish captures a provider session for the configured source.
func (a *Adapter) OpenPublish(ctx context.Context, b db.IssueSyncBinding) (issuesync.PublishSession, error) {
	c, err := DecodeConfig(b.Config)
	if err != nil {
		return nil, issuesync.NewPublicationValidationError(issuesync.PublicationBindingInvalid)
	}
	if a.fetcher == nil {
		return nil, fmt.Errorf("todoist publishing requires a fetcher")
	}
	if b.Provider != "todoist" || b.SourceKey != c.SourceKey() || b.RemoteID != c.RemoteID() {
		return nil, issuesync.NewPublicationValidationError(issuesync.PublicationBindingInvalid)
	}
	raw, err := a.fetcher.ForRun(ctx, c)
	if err != nil {
		return nil, err
	}
	session, ok := raw.(*clientSession)
	if !ok {
		return nil, fmt.Errorf("todoist session does not support publishing")
	}
	return &todoistPublishSession{session: session, config: c}, nil
}
func (s *todoistPublishSession) Create(ctx context.Context, issue db.Issue, admit func(context.Context) error) (db.IssuePublicationRemote, error) {
	var zero db.IssuePublicationRemote
	if ValidateID(s.config.ProjectID) != nil {
		return zero, issuesync.NewPublicationValidationError(issuesync.PublicationBindingInvalid)
	}
	if strings.TrimSpace(issue.Title) == "" || !issuesync.PublishableText(issue.Title, 1<<20) || !issuesync.PublishableText(issue.Body, 1<<20) {
		return zero, issuesync.NewPublicationValidationError(issuesync.PublicationContentInvalid)
	}
	if _, err := s.session.Project(ctx, s.config); err != nil {
		return zero, err
	}
	if err := admit(ctx); err != nil {
		return zero, err
	}
	id, err := s.session.addTask(ctx, issue.Title, issue.Body)
	if err != nil {
		return zero, err
	}
	// The task exists now, so every later failure keeps its ID for recovery.
	created := db.IssuePublicationRemote{ExternalID: "task:" + id}
	remote, err := s.ReadCreated(ctx, created)
	if err != nil {
		return created, err
	}
	return remote, nil
}

// addTask creates one task and returns its ID. It uses the Sync API because
// the REST create always turns "@name" in the content into a label and removes
// it from the title; only item_add can switch that off. The command is sent once.
// huma-check:external
func (s *clientSession) addTask(ctx context.Context, title, body string) (string, error) {
	const action = "create Todoist task"
	command := todoistCommand{Type: "item_add", UUID: uuid.New(), TempID: uuid.New(), Args: todoistItemAdd{Content: title, Description: body, ProjectID: s.config.ProjectID}}
	commands, err := json.Marshal([]todoistCommand{command})
	if err != nil {
		return "", err
	}
	form := url.Values{"commands": {string(commands)}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.config.APIOrigin+"/api/v1/sync", strings.NewReader(form))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.client.http.Do(req) //nolint:gosec // G704: allowlisted Todoist origin.
	if err != nil {
		return "", &issuesync.StatusError{Message: "cannot " + action, Cause: err}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", issuesync.RejectedCreate(statusCodeError(resp.StatusCode, action))
	}
	var result struct {
		SyncStatus    map[string]jsontext.Value `json:"sync_status"`
		TempIDMapping map[string]string         `json:"temp_id_mapping"`
	}
	if json.UnmarshalRead(io.LimitReader(resp.Body, 1<<20), &result) != nil {
		return "", fmt.Errorf("invalid Todoist creation response")
	}
	// Todoist answers HTTP 200 even when it refused the command.
	status := result.SyncStatus[command.UUID.String()]
	var refused struct {
		HTTPCode int `json:"http_code"`
	}
	if status.Kind() == '{' && json.Unmarshal(status, &refused) == nil && refused.HTTPCode >= 400 {
		return "", issuesync.RejectedCreate(statusCodeError(refused.HTTPCode, action))
	}
	id := result.TempIDMapping[command.TempID.String()]
	if string(status) != `"ok"` || ValidateID(id) != nil {
		return "", fmt.Errorf("invalid Todoist creation response")
	}
	return id, nil
}
func todoistPublicationObservation(c Config, row Task) db.IssuePublicationRemote {
	obs := observation(row)
	r := db.IssuePublicationRemote{ExternalID: "task:" + row.ID, URL: "https://app.todoist.com/app/task/" + row.ID, Status: obs.Status, RawStatus: obs.RawStatus, ClosedReason: obs.ClosedReason, Version: obs.Version}
	if batch, err := BuildImportBatch(c, []Task{row}); err == nil {
		r.SourceSnapshot = db.SnapshotImport(batch, batch.Items[0])
	}
	if !row.UpdatedAtUnknown {
		r.SourceUpdatedAt = &obs.Version
	}
	return r
}
func (s *todoistPublishSession) ReadCreated(ctx context.Context, identity db.IssuePublicationRemote) (db.IssuePublicationRemote, error) {
	var zero db.IssuePublicationRemote
	id := strings.TrimPrefix(identity.ExternalID, "task:")
	if ValidateID(id) != nil || strings.ContainsAny(id, "/:?#\\") {
		return zero, fmt.Errorf("todoist adoption requires a task ID")
	}
	if _, err := s.session.Project(ctx, s.config); err != nil {
		return zero, err
	}
	row, err := s.session.currentTask(ctx, s.config, StatusTarget{ID: id})
	if err != nil {
		return zero, err
	}
	if row.ID != id || row.ProjectID != s.config.ProjectID || row.Deleted {
		return zero, fmt.Errorf("todoist task is outside the selected project")
	}
	return todoistPublicationObservation(s.config, row), nil
}

var _ issuesync.PublishAdapter = (*Adapter)(nil)
var _ issuesync.PublishSession = (*todoistPublishSession)(nil)
