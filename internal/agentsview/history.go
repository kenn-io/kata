package agentsview

import (
	"encoding/json/v2"
	"net/url"
	"strings"

	"go.kenn.io/kata/internal/httpurl"
	"go.kenn.io/kata/internal/transcript"
)

// CloseHistoryURL returns a display locator for a close event when its recorded
// URL was produced from a configured former base.
func (s *Service) CloseHistoryURL(payload string) string {
	if s == nil {
		return ""
	}
	s.mu.RLock()
	cfg := s.cfg
	s.mu.RUnlock()
	if cfg.BrowserURL == "" || len(cfg.FormerURLs) == 0 {
		return ""
	}
	var object struct {
		Transcript transcript.Transcript `json:"transcript"`
	}
	if json.Unmarshal([]byte(payload), &object) != nil || object.Transcript.URL == "" {
		return ""
	}
	t := object.Transcript
	recorded, err := historyURLKey(t.URL)
	if err != nil {
		return ""
	}
	link, err := t.Link(cfg.BrowserURL)
	if err != nil {
		return ""
	}
	// Reuse Link's validated routing suffix for every exact former-base match.
	currentBase, err := historyURLKey(cfg.BrowserURL)
	if err != nil {
		return ""
	}
	currentLink, err := historyURLKey(link)
	if err != nil {
		return ""
	}
	suffix, ok := strings.CutPrefix(currentLink, currentBase+"/")
	if !ok {
		return ""
	}
	for _, base := range cfg.FormerURLs {
		key, err := historyURLKey(base)
		if err == nil && key+"/"+suffix == recorded {
			return link
		}
	}
	return ""
}

// Compare decoded path segments so equivalent escapes match without treating
// an escaped slash as a path separator.
func historyURLKey(raw string) (string, error) {
	canonical, err := httpurl.CanonicalHTTPBaseURL(raw)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(canonical)
	if err != nil {
		return "", err
	}
	segments := strings.Split(u.EscapedPath(), "/")
	for i, segment := range segments {
		decoded, err := url.PathUnescape(segment)
		if err != nil {
			return "", err
		}
		segments[i] = url.PathEscape(decoded)
	}
	return u.Scheme + "://" + u.Host + strings.Join(segments, "/"), nil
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
