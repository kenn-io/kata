package db

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
)

// CommentFindingsEventFeature identifies support for review finding fields on
// comments. A peer without it would store such a comment as a plain comment.
const CommentFindingsEventFeature = "comment_findings_v1"

// payloadCommentFindingsFeature fences comment events and issue documents
// that carry a finding severity, scope, key or disposition.
func payloadCommentFindingsFeature(kind, payload string) (string, error) {
	if kind != "projection.issue" && !strings.HasPrefix(kind, "issue.") {
		return "", nil
	}
	var body struct {
		CommentFinding
		Comments []struct{ CommentFinding } `json:"comments"`
		Snapshot jsontext.Value             `json:"snapshot"`
	}
	// An unparsable payload names no feature; the entry validators report it.
	if payload == "" || json.Unmarshal([]byte(payload), &body) != nil {
		return "", nil
	}
	carries := body.CommentFinding != CommentFinding{}
	for _, comment := range body.Comments {
		carries = carries || comment.CommentFinding != CommentFinding{}
	}
	if carries {
		return CommentFindingsEventFeature, nil
	}
	if kind == "issue.moved" && len(body.Snapshot) > 0 {
		return payloadCommentFindingsFeature("projection.issue", string(body.Snapshot))
	}
	return "", nil
}
