package db

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
)

// CommentFindingsEventFeature identifies support for review finding fields
// and accept_risk replies on comments. A peer without it would store a finding
// as a plain comment and reject an accept_risk reply.
const CommentFindingsEventFeature = "comment_findings_v1"

// payloadCommentFindingsFeature fences comment events and issue documents
// that carry a finding severity, scope or key, or an accept_risk reply.
func payloadCommentFindingsFeature(kind, payload string) (string, error) {
	if kind != "projection.issue" && !strings.HasPrefix(kind, "issue.") {
		return "", nil
	}
	type findingComment struct {
		CommentFinding
		ReplyKind string `json:"reply_kind"`
	}
	var body struct {
		findingComment
		Comments []findingComment `json:"comments"`
		Snapshot jsontext.Value   `json:"snapshot"`
	}
	// An unparsable payload names no feature; the entry validators report it.
	if payload == "" || json.Unmarshal([]byte(payload), &body) != nil {
		return "", nil
	}
	carries := func(c findingComment) bool {
		return c.CommentFinding != CommentFinding{} || c.ReplyKind == ReplyKindAcceptRisk
	}
	found := carries(body.findingComment)
	for _, comment := range body.Comments {
		found = found || carries(comment)
	}
	if found {
		return CommentFindingsEventFeature, nil
	}
	if kind == "issue.moved" && len(body.Snapshot) > 0 {
		return payloadCommentFindingsFeature("projection.issue", string(body.Snapshot))
	}
	return "", nil
}
