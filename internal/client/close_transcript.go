package client

import (
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/transcript"
	"go.kenn.io/kata/pkg/client/generated"
)

// CloseTranscriptEligible excludes closes without evidence, including a
// wontfix with no refutation, before either client looks up a session or project.
func CloseTranscriptEligible(body *generated.CloseIssueBody) bool {
	return len(body.Evidence) > 0
}

// CloseTranscript binds a validated session to the issue's current project.
// Only a project without its own entry can fall back to the global policy.
type CloseTranscript struct {
	Session        *transcript.Transcript
	Selection      *generated.TranscriptSelection
	globalFallback bool
}

// SelectCloseTranscript applies the client's recording policy to a validated,
// URL-free session after the caller checks cfg.AnyEnabled. A zero project
// ID with project entries means lookup failed. A bad locator leaves the session
// usable, so callers can warn and still attach the identifier.
func SelectCloseTranscript(cfg config.CloseTranscriptConfig, session transcript.Transcript, projectID int64, name string) (CloseTranscript, error) {
	c := CloseTranscript{Session: &session}
	target := cfg.Target(name)
	if len(cfg.Project) > 0 {
		if projectID == 0 {
			c.Selection = &generated.TranscriptSelection{Record: cfg.ForceEnabled()}
			return c, nil
		}
		record := *target.Mode != config.CloseTranscriptOff
		c.Selection = &generated.TranscriptSelection{ProjectID: projectID, Record: record}
		_, configured := cfg.Project[name]
		c.globalFallback = !configured && record
		if !record {
			return c, nil
		}
	}
	if target.AgentsViewURL != "" {
		link, err := session.Link(target.AgentsViewURL)
		if err != nil {
			return c, err
		}
		session.URL = link
	}
	return c, nil
}

// Attach adds the supported fields for a selected session and returns the
// missing API version if the daemon is too old to record it.
func (c CloseTranscript) Attach(body *generated.CloseIssueBody, keyed bool, reported string) string {
	supports := func(required string) bool {
		compatible, _ := APIVersionAtLeast(reported, required)
		return compatible
	}
	const selectionAPI = "0.52.0"
	if c.Selection != nil && supports(selectionAPI) {
		body.TranscriptSelection = c.Selection
		// Only keyed requests need an opted-out candidate for replay identity.
		if !c.Selection.Record && !keyed {
			return ""
		}
	} else {
		if c.Selection != nil && !c.globalFallback {
			return selectionAPI
		}
		required := "0.34.0"
		if c.Session.Agent == "claude" || c.Session.Agent == "codex" {
			required = "0.26.0"
		}
		if !supports(required) {
			return required
		}
	}
	body.Transcript = &generated.Transcript{
		Agent: generated.TranscriptAgent(c.Session.Agent), SessionID: c.Session.SessionID,
	}
	if c.Session.URL != "" {
		body.Transcript.URL = &c.Session.URL
	}
	return ""
}
