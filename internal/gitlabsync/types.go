package gitlabsync

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kata/internal/config"
)

const (
	// Provider is the issue sync provider key.
	Provider       = "gitlab"
	actorGitLab    = "gitlab-sync"
	gitlabGhost    = "gitlab-ghost"
	defaultHost    = "gitlab.com"
	maxProjectPath = 1024
)

// User is the subset of a GitLab user object needed for imports.
type User struct {
	Username string `json:"username"`
}

// Issue is the subset of a GitLab REST issue row needed for imports.
type Issue struct {
	ID             int64      `json:"id"`
	IID            int        `json:"iid"`
	ProjectID      int64      `json:"project_id"`
	MovedToID      *int64     `json:"moved_to_id"`
	Title          string     `json:"title"`
	Description    *string    `json:"description"`
	State          string     `json:"state"`
	IssueType      string     `json:"issue_type"`
	Confidential   bool       `json:"confidential"`
	WebURL         string     `json:"web_url"`
	UserNotesCount int        `json:"user_notes_count"`
	Author         *User      `json:"author"`
	Assignees      []User     `json:"assignees"`
	Labels         []string   `json:"labels"`
	CreatedAt      *time.Time `json:"created_at"`
	UpdatedAt      *time.Time `json:"updated_at"`
	ClosedAt       *time.Time `json:"closed_at"`
}

// Moved reports whether GitLab moved this issue to another project. GitLab
// closes the original issue and records the destination issue's global ID in
// moved_to_id.
func (i Issue) Moved() bool { return i.MovedToID != nil && *i.MovedToID > 0 }

// Note is the subset of a GitLab issue note needed for imports.
type Note struct {
	ID        int64      `json:"id"`
	Body      string     `json:"body"`
	System    bool       `json:"system"`
	Internal  bool       `json:"internal"`
	Author    *User      `json:"author"`
	CreatedAt *time.Time `json:"created_at"`
}

// Project is the subset of a GitLab project object needed for binding.
type Project struct {
	ID                int64  `json:"id"`
	PathWithNamespace string `json:"path_with_namespace"`
	WebURL            string `json:"web_url"`
}

// Binding names one GitLab project on one host. ProjectID is zero only while
// enable resolves a path to its immutable numeric identity.
type Binding struct {
	Host        string
	ProjectPath string
	ProjectID   int64
}

// Config is the provider-owned binding configuration. It never holds tokens.
type Config struct {
	Since       string `json:"since,omitempty"`
	Host        string `json:"host"`
	ProjectPath string `json:"project_path"`
	ProjectID   int64  `json:"project_id"`
	TitlePrefix *bool  `json:"title_prefix"`
	StatusSync  string `json:"status_sync,omitempty"`
}

// Binding converts the stored config into a credential and request scope.
func (c Config) Binding() Binding {
	return Binding{Host: c.Host, ProjectPath: c.ProjectPath, ProjectID: c.ProjectID}
}

// DisplayName is the human project path.
func (c Config) DisplayName() string { return c.ProjectPath }

// SourceKey is the immutable import source for this project on this host.
func (c Config) SourceKey() string { return SourceKey(c.Host, c.ProjectID) }

// RemoteID is the numeric GitLab project ID.
func (c Config) RemoteID() string { return strconv.FormatInt(c.ProjectID, 10) }

// SourceKey identifies a project by host and numeric ID; paths can change.
func SourceKey(host string, projectID int64) string {
	return "gitlab:" + host + ":" + strconv.FormatInt(projectID, 10)
}

// UseTitlePrefix reports whether titles get the [GitLab #N] prefix.
func (c Config) UseTitlePrefix() bool { return c.TitlePrefix == nil || *c.TitlePrefix }

// SinceTime returns the optional configured updated-after cutoff.
func (c Config) SinceTime() (*time.Time, error) { return ParseSince(c.Since) }

// Validate checks the identity and options needed for fetch operations.
func (c Config) Validate() error {
	if c.StatusSync != "" && c.StatusSync != "one-way" && c.StatusSync != "two-way" {
		return fmt.Errorf("GitLab status sync must be one-way or two-way")
	}
	if !config.ValidGitLabHost(c.Host) {
		return fmt.Errorf("GitLab sync config requires a bare host")
	}
	if _, err := NormalizeProjectPath(c.ProjectPath); err != nil {
		return err
	}
	if c.ProjectID <= 0 {
		return fmt.Errorf("GitLab sync config requires a numeric project_id")
	}
	_, err := c.SinceTime()
	return err
}

// EncodeConfig validates, defaults, and serializes a binding config.
func EncodeConfig(c Config) (jsontext.Value, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if c.TitlePrefix == nil {
		c.TitlePrefix = new(true)
	}
	if c.StatusSync == "" {
		c.StatusSync = "one-way"
	}
	c.ProjectPath, _ = NormalizeProjectPath(c.ProjectPath)
	at, _ := ParseSince(c.Since)
	c.Since = ""
	if at != nil {
		c.Since = at.Format(time.RFC3339)
	}
	return json.Marshal(c)
}

// DecodeConfig reads and validates a stored binding config. Private status
// scan state shares the column and is ignored here.
func DecodeConfig(raw jsontext.Value) (Config, error) {
	var c Config
	if err := json.Unmarshal(raw, &c); err != nil {
		return Config{}, fmt.Errorf("decode GitLab sync config: %w", err)
	}
	if err := c.Validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}

// ParseSince parses an optional updated-after cutoff. Dates mean midnight UTC.
func ParseSince(value string) (*time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		parsed, err = time.Parse(time.DateOnly, value)
	}
	if err != nil || strings.ContainsAny(value, ".,") {
		return nil, fmt.Errorf("GitLab sync since must be YYYY-MM-DD or RFC3339 with whole seconds")
	}
	parsed = parsed.UTC()
	if parsed.Year() < 1 || parsed.Year() > 9999 {
		return nil, fmt.Errorf("GitLab sync since must remain a four-digit RFC3339 year in UTC")
	}
	return &parsed, nil
}

// NormalizeProjectPath accepts group/project or nested group/sub/project paths.
// GitLab paths are case-insensitive for lookup but displayed as returned, so
// the server's path_with_namespace replaces user input after validation.
func NormalizeProjectPath(path string) (string, error) {
	path = strings.Trim(strings.TrimSpace(path), "/")
	path = strings.TrimSuffix(path, ".git")
	if path == "" || len(path) > maxProjectPath {
		return "", fmt.Errorf("GitLab project must be a namespace/project path")
	}
	segments := strings.Split(path, "/")
	if len(segments) < 2 {
		return "", fmt.Errorf("GitLab project must be a namespace/project path")
	}
	for _, segment := range segments {
		if segment == "" || segment == "." || segment == ".." || segment == "-" || strings.ContainsAny(segment, " \t\r\n%?#\\@:") {
			return "", fmt.Errorf("GitLab project path segment %q is invalid", segment)
		}
	}
	return strings.Join(segments, "/"), nil
}
