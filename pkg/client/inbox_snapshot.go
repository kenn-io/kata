package client

import (
	clientinternal "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// InboxSnapshotChecksum accumulates the visible rows of a complete inbox walk.
// Add pages in order, including empty pages, then compare Sum with the frame.
type InboxSnapshotChecksum struct {
	sum clientinternal.InboxSnapshotAccumulator
}

// AddPage adds one page to the checksum.
func (s *InboxSnapshotChecksum) AddPage(page *generated.ListInboxResponse) {
	for _, r := range page.Requests {
		s.sum.AddRequest(clientinternal.InboxSnapshotRequest{IssueUID: r.IssueUID, ProjectUID: r.ProjectUID, Ref: r.Ref, QualifiedRef: r.QualifiedRef, WebURL: optional(r.WebURL), Title: r.Title, From: r.From, FromAddress: r.FromAddress, Teammate: optional(r.Teammate), Message: r.Message, Re: optional(r.Re), Kind: optional(r.Kind), Broadcast: r.Broadcast != nil && *r.Broadcast})
	}
	for _, id := range page.Oversized {
		s.sum.AddOversized(id)
	}
}
func optional(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// Sum returns the versioned checksum of all pages added so far.
func (s *InboxSnapshotChecksum) Sum() string { return s.sum.Sum() }
