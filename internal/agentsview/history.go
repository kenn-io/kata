package agentsview

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/url"
	"strings"

	"go.kenn.io/kata/internal/httpurl"
	"go.kenn.io/kata/internal/transcript"
)

// RewriteClosePayload derives a display locator without changing the stored event.
func (s *Service) RewriteClosePayload(payload string) string {
	if s == nil {
		return payload
	}
	s.mu.RLock()
	cfg := s.cfg
	s.mu.RUnlock()
	if cfg.BrowserURL == "" || len(cfg.FormerURLs) == 0 {
		return payload
	}
	var object map[string]jsontext.Value
	if json.Unmarshal([]byte(payload), &object) != nil {
		return payload
	}
	var t transcript.Transcript
	if json.Unmarshal(object["transcript"], &t) != nil || t.URL == "" {
		return payload
	}
	parsed, err := url.Parse(t.URL)
	if err != nil {
		return payload
	}
	for _, segment := range strings.Split(parsed.Path, "/") {
		if segment == "." || segment == ".." {
			return payload
		}
	}
	recorded, err := httpurl.CanonicalHTTPBaseURL(t.URL)
	if err != nil {
		return payload
	}
	matched := false
	for _, base := range cfg.FormerURLs {
		prefix := strings.TrimRight(base, "/")
		if recorded == prefix || strings.HasPrefix(recorded, prefix+"/") {
			matched = true
			break
		}
	}
	if !matched {
		return payload
	}
	link, err := t.Link(cfg.BrowserURL)
	if err != nil {
		return payload
	}
	var fields map[string]jsontext.Value
	if json.Unmarshal(object["transcript"], &fields) != nil {
		return payload
	}
	fields["url"], _ = json.Marshal(link)
	object["transcript"], _ = json.Marshal(fields)
	result, err := json.Marshal(object)
	if err != nil {
		return payload
	}
	return string(result)
}

// HistoryTargets returns the non-secret link configuration for snapshot validators.
func (s *Service) HistoryTargets() []string {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.cfg.FormerURLs) == 0 {
		return nil
	}
	return append([]string{s.cfg.BrowserURL}, s.cfg.FormerURLs...)
}
