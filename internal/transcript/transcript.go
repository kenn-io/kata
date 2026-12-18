// Package transcript carries session provenance separately from completion
// evidence. It never reads chat files or contacts a transcript service.
package transcript

import (
	"errors"
	"net/url"
	"strings"

	"go.kenn.io/kata/internal/lazyre"
)

var agentPattern = lazyre.New(`^[a-z0-9][a-z0-9-]*$`)

var sessionIDPattern = lazyre.New(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)

var nativeSessionIDPattern = lazyre.New(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// sessionIDRule keeps Claude Code and Codex on their native session UUIDs;
// other agents' IDs are a bounded URL-safe token.
func sessionIDRule(agent string) *lazyre.Regexp {
	if agent == "claude" || agent == "codex" {
		return nativeSessionIDPattern
	}
	return sessionIDPattern
}

// Transcript identifies an agent and session ID. The optional URL is a
// locator, not a claim that AgentsView has indexed the session.
type Transcript struct {
	Agent     string `json:"agent" required:"true" pattern:"^[a-z0-9][a-z0-9-]*$" maxLength:"32"`
	SessionID string `json:"session_id" required:"true" pattern:"^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$" maxLength:"128"`
	URL       string `json:"url,omitempty"`
}

// Validate rejects unsupported session identifiers and unsafe locators.
func (t Transcript) Validate() error {
	if !ValidAgent(t.Agent) {
		return errors.New("transcript agent must be a lowercase alphanumeric or hyphen token starting with a letter or digit, at most 32 characters")
	}
	if !sessionIDRule(t.Agent).MatchString(t.SessionID) {
		return errors.New("transcript session_id must be a UUID for claude and codex; for other agents it must start with a letter or digit and contain only letters, digits, dots, underscores, or hyphens, at most 128 characters")
	}
	if t.URL != "" {
		if _, err := parseURL(t.URL); err != nil {
			return err
		}
	}
	return nil
}

// ValidAgent reports whether agent is a lowercase alphanumeric or hyphen
// token starting with a letter or digit, at most 32 characters.
func ValidAgent(agent string) bool {
	return len(agent) <= 32 && agentPattern.MatchString(agent)
}

// Link follows AgentsView's native-session router (including pg serve).
// Imported archives with host-namespaced IDs need their own verified locator.
func (t Transcript) Link(base string) (string, error) {
	if err := t.Validate(); err != nil {
		return "", err
	}
	u, err := parseURL(base)
	if err != nil {
		return "", err
	}
	// Keep escaped prefixes intact: a configured %2F is part of a segment,
	// not a new path separator. Valid session IDs contain no URL delimiters.
	u.RawPath = strings.TrimRight(u.EscapedPath(), "/") + "/sessions/" + t.sessionPath()
	u.Path, err = url.PathUnescape(u.RawPath)
	if err != nil {
		return "", errors.New("invalid transcript URL path")
	}
	return u.String(), nil
}

// sessionPath is the route Link appends after sessions/: Claude IDs alone,
// other agents' as <agent>/<id>.
func (t Transcript) sessionPath() string {
	if t.Agent == "claude" {
		return t.SessionID
	}
	return t.Agent + "/" + t.SessionID
}

// ArchiveID is the canonical AgentsView archive ID Link's route opens:
// AgentsView joins the route's segments with a colon.
func (t Transcript) ArchiveID() string {
	return strings.Replace(t.sessionPath(), "/", ":", 1)
}

// LinkBase returns the AgentsView base URL that Link built t.URL from, or
// false when t.URL is not such a link.
func (t Transcript) LinkBase() (string, bool) {
	return strings.CutSuffix(t.URL, "/sessions/"+t.sessionPath())
}

func parseURL(value string) (*url.URL, error) {
	u, err := url.Parse(value)
	if err != nil || u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		// Never echo an invalid URL: it may contain a credential.
		return nil, errors.New("transcript URL must be absolute HTTP(S) without credentials, query, or fragment")
	}
	return u, nil
}
