package daemon

import (
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"hash"
	"strings"

	"go.kenn.io/kata/internal/api"
	clientinternal "go.kenn.io/kata/internal/client"
)

// inboxProjection retains dependencies of visible requests, including oversized markers.
type inboxProjection struct {
	hash.Hash
	suffixes map[int64]map[string]bool
	issues   map[string]bool
}

func newInboxProjection() *inboxProjection {
	return &inboxProjection{Hash: sha256.New(), suffixes: make(map[int64]map[string]bool), issues: make(map[string]bool)}
}

func (p *inboxProjection) observe(projectID int64, row api.InboxRequest, oversized bool) {
	if p == nil {
		return
	}
	p.issues[row.IssueUID] = true
	if row.Kind != "" && row.Re != "" {
		suffix := "*"
		if len(row.Re) == 26 {
			suffix = strings.ToUpper(row.Re[len(row.Re)-6:])
		}
		if p.suffixes[projectID] == nil {
			p.suffixes[projectID] = make(map[string]bool)
		}
		p.suffixes[projectID][suffix] = true
	}
	if oversized {
		clientinternal.WriteInboxSnapshotRequest(p.Hash, snapshotRequest(row))
	}
}

// Only the exact scalar title edit shape is safe to discard. Unknown fields,
// missing identities and other updates can change membership or visibility.
func (p *inboxProjection) titleMayMatter(msg StreamMsg) bool {
	if p == nil || msg.Event.IssueUID == nil || *msg.Event.IssueUID == "" {
		return true
	}
	var payload map[string]jsontext.Value
	if json.Unmarshal([]byte(msg.Event.Payload), &payload) != nil || len(payload) != 3 {
		return true
	}
	for _, key := range []string{"title", "old_title", "updated_at"} {
		var value string
		if raw, ok := payload[key]; !ok || raw.Kind() != '"' || json.Unmarshal(raw, &value) != nil {
			return true
		}
	}
	return p.issues[*msg.Event.IssueUID]
}

func (p *inboxProjection) commentMayMatter(msg StreamMsg) bool {
	if p == nil || msg.ProjectID == 0 {
		return true
	}
	var payload struct {
		CommentUID string `json:"comment_uid"`
	}
	if json.Unmarshal([]byte(msg.Event.Payload), &payload) != nil || len(payload.CommentUID) != 26 {
		return true
	}
	refs := p.suffixes[msg.ProjectID]
	return refs["*"] || refs[strings.ToUpper(payload.CommentUID[20:])]
}
