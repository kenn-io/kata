package client

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
)

// InboxSnapshotRequest contains the visible fields in checksum order.
type InboxSnapshotRequest struct {
	IssueUID, ProjectUID, Ref, QualifiedRef, WebURL, Title, From, FromAddress, Teammate, Message, Re, Kind string
	Broadcast                                                                                              bool
}

// InboxSnapshotAccumulator hashes request and oversized sequences independently.
type InboxSnapshotAccumulator struct{ requests, oversized hash.Hash }

func writeInboxSnapshotString(h hash.Hash, s string) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(s)))
	_, _ = h.Write(length[:])
	_, _ = h.Write([]byte(s))
}

// WriteInboxSnapshotRequest appends one framed request to h.
func WriteInboxSnapshotRequest(h hash.Hash, r InboxSnapshotRequest) {
	for _, s := range []string{r.IssueUID, r.ProjectUID, r.Ref, r.QualifiedRef, r.WebURL, r.Title, r.From, r.FromAddress, r.Teammate, r.Message, r.Re, r.Kind} {
		writeInboxSnapshotString(h, s)
	}
	var b [1]byte
	if r.Broadcast {
		b[0] = 1
	}
	_, _ = h.Write(b[:])
}

// AddRequest appends a visible request.
func (a *InboxSnapshotAccumulator) AddRequest(r InboxSnapshotRequest) {
	if a.requests == nil {
		a.requests = sha256.New()
	}
	WriteInboxSnapshotRequest(a.requests, r)
}

// AddOversized appends a visible oversized identifier.
func (a *InboxSnapshotAccumulator) AddOversized(s string) {
	if a.oversized == nil {
		a.oversized = sha256.New()
	}
	writeInboxSnapshotString(a.oversized, s)
}

// Sum returns the versioned digest without changing the accumulator.
func (a *InboxSnapshotAccumulator) Sum() string {
	empty := sha256.Sum256(nil)
	requests, oversized := empty[:], empty[:]
	if a.requests != nil {
		requests = a.requests.Sum(nil)
	}
	if a.oversized != nil {
		oversized = a.oversized.Sum(nil)
	}
	h := sha256.New()
	_, _ = h.Write(requests)
	_, _ = h.Write(oversized)
	return "v1:" + hex.EncodeToString(h.Sum(nil))
}
