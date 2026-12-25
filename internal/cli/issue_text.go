package cli

import (
	"go.kenn.io/kata/internal/textsafe"
)

// LinkPeerForCLI mirrors api.LinkPeer for the show command's decode path. UID
// is the stable handle; ShortID is the bare human-readable display. Project
// and QualifiedID are always populated (0.2.0) and used for cross-project
// rendering: when the peer's project differs from the subject's, QualifiedID
// is shown instead of ShortID.
type LinkPeerForCLI struct {
	UID         string `json:"uid"`
	ShortID     string `json:"short_id"`
	Project     string `json:"project"`
	QualifiedID string `json:"qualified_id"`
}

// PeerRefForDisplay renders a peer's ref bare when its project is
// subjectProject, and qualified ("project#short_id") otherwise. An empty
// subjectProject qualifies every ref.
// QualifiedID embeds a project name — user-supplied data that can reach the
// DB unvalidated through crafted import envelopes — and this helper feeds
// human terminal sinks only (show link lines, create/edit echoes), so it
// sanitizes like every other user-authored field. JSON paths marshal the
// wire structs directly and keep the daemon's raw bytes.
func PeerRefForDisplay(p LinkPeerForCLI, subjectProject string) string {
	if p.Project != "" && p.Project != subjectProject {
		return textsafe.Line(p.QualifiedID)
	}
	return textsafe.Line(p.ShortID)
}
