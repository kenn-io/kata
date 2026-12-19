package db

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"slices"

	"go.kenn.io/kata/internal/uid"
)

// RootAttributionSigner is owner-local transient signing material. It is never
// part of an API, transport record or database backup.
type RootAttributionSigner struct {
	AuthorityUID string
	PrivateKey   ed25519.PrivateKey `json:"-"`
}

// DirectReceiptPage is the optional proof page returned alongside an ordinary
// direct-spoke event poll. Root material is included when the receiver may need
// to enroll or walk a signed key-rotation chain before applying receipts.
type DirectReceiptPage struct {
	Overlap            bool                 `json:"-"`
	ProjectUID         string               `json:"project_uid"`
	SignsDirect        bool                 `json:"signs_direct"`
	More               bool                 `json:"more"`
	KeyID              string               `json:"key_id,omitempty"`
	Receipts           []AttributionReceipt `json:"receipts"`
	Root               *RootKeyPin          `json:"root,omitempty"`
	EnrollmentRoot     *RootKeyPin          `json:"enrollment_root,omitempty"`
	RootKeyTransitions []RootKeyTransition  `json:"root_key_transitions,omitempty"`
}

// DirectReceiptState is the local direct-receipt cursor and negotiation state.
// Present distinguishes a legacy hub (no negotiated page yet) from the default
// epoch-one cursor used for a negotiated but empty stream.
// Persisted format version 1 is strict; incompatible changes require a new version.
type DirectReceiptState struct {
	EventUID    string `json:"event_uid,omitempty"`
	Signature   string `json:"signature,omitempty"`
	Replay      bool   `json:"replay,omitempty"`
	Version     int    `json:"version"`
	Epoch       int64  `json:"epoch"`
	Sequence    int64  `json:"sequence"`
	SignsDirect bool   `json:"signs_direct"`
	More        bool   `json:"more"`
	Present     bool   `json:"-"`

	// Last push covered by an applied poll. A later push still needs a
	// receipt poll even if access was unavailable when it was acknowledged.
	PushCursorEventID int64 `json:"push_cursor_event_id,omitempty"`
}

// DecodeDirectReceiptState validates persisted negotiation state.
func DecodeDirectReceiptState(raw string) (DirectReceiptState, error) {
	var state DirectReceiptState
	if err := json.Unmarshal([]byte(raw), &state, json.RejectUnknownMembers(true)); err != nil {
		return state, fmt.Errorf("decode direct receipt state: %w", err)
	}
	if state.Version != 1 {
		return state, errors.New("unsupported direct receipt state version")
	}
	if state.Epoch <= 0 || state.Sequence < 0 || state.PushCursorEventID < 0 {
		return state, errors.New("invalid direct receipt state cursor")
	}
	state.Present = true
	return state, nil
}

// DirectReceiptMetadataPrefix namespaces the negotiated direct-spoke cursor
// in the existing metadata table; no schema bump is needed for this state.
const DirectReceiptMetadataPrefix = "federation.direct_receipts."

// DirectReceiptMetadataKey names the local negotiated direct-receipt cursor.
func DirectReceiptMetadataKey(projectUID string) string {
	return DirectReceiptMetadataPrefix + projectUID
}

// ClearDirectReceiptNegotiationTx removes only local negotiation state and
// pending creation intent. Retained root pins and receipts are public evidence
// and must survive a leave or a rebind of the project.
func ClearDirectReceiptNegotiationTx(ctx context.Context, tx interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, projectUID string) error {
	pending := PendingCreationMetadataPrefix + projectUID + "."
	_, err := tx.ExecContext(ctx, `DELETE FROM meta
		WHERE key=$1 OR substr(key,1,length($2))=$2`, DirectReceiptMetadataKey(projectUID), pending)
	return err
}

// DirectReceiptBindingChanged reports whether a rebind leaves the direct
// receipt stream attached to a different hub or actor. Temporarily disabling
// the same target preserves the cursor for leave recovery; a changed target
// must start negotiation from its own proof history.
func DirectReceiptBindingChanged(previous *FederationBinding, next FederationBinding) bool {
	if previous == nil || !previous.IsDirectSpoke() {
		return false
	}
	return !next.IsDirectSpoke() || previous.HubURL != next.HubURL ||
		previous.HubProjectID != next.HubProjectID || previous.HubProjectUID != next.HubProjectUID ||
		previous.Actor != next.Actor
}

// AttributionStorage keeps proofs separately from compactable source history.
// Callers must use authenticated enrollment IDs, never caller-supplied actors.
type AttributionStorage interface {
	RotateRootAuthority(context.Context, RootKeyTransition) error
	RootKeyTransitions(context.Context, string) ([]RootKeyTransition, error)
	PinRootAuthority(context.Context, RootKeyPin) error
	RootAuthority(context.Context, string) (RootKeyPin, error)
	RecordRootAttribution(context.Context, int64, RemoteEvent, RootAttributionSigner) (AttributionReceipt, error)
	ApplyUpstreamAttribution(context.Context, RootKeyPin, AttributionReceipt) error
	EntityAttribution(context.Context, string, string, string) (AttributionReceipt, error)
	AttributionReceiptsAfter(context.Context, string, int64, int64, int, ...string) ([]AttributionReceipt, error)
	ExportAttribution(context.Context, ExportFilter) iter.Seq2[ImportRecord, error]
}

// EntityProvenance records original creation, not the most recent editor.
type EntityProvenance struct {
	ProjectUID string `json:"project_uid"`
	Kind       string `json:"kind"`
	EntityUID  string `json:"entity_uid"`
	EventUID   string `json:"event_uid"`
}

// ImportKind identifies pinned public root keys in owner backups.
func (*RootKeyPin) ImportKind() string { return "federation_root_key" }

// ImportKind identifies signed root acceptance receipts in owner backups.
func (*AttributionReceipt) ImportKind() string { return "federation_event_provenance" }

// ImportKind identifies retained entity creation attribution in owner backups.
func (*EntityProvenance) ImportKind() string { return "federation_entity_provenance" }

// ValidateRootKeyPin checks project, authority and public key identity.
func ValidateRootKeyPin(pin RootKeyPin) error {
	if !uid.Valid(pin.ProjectUID) || !uid.Valid(pin.AuthorityUID) || len(pin.PublicKey) != ed25519.PublicKeySize || pin.KeyID != RootPublicKeyID(pin.PublicKey) {
		return errors.New("invalid root authority pin")
	}
	return nil
}

// ProjectAttributionVisible intersects the native request grant before queries.
func ProjectAttributionVisible(ctx context.Context, projectUID string) bool {
	allowed, restricted := AuthorizedProjects(ctx)
	return !restricted || slices.Contains(allowed, projectUID)
}

// EventCreationProvenance reads source declarations without changing bytes/hash.
// Legacy snapshots carry no creation proof; reset manifests provide explicit refs.
func EventCreationProvenance(event RemoteEvent) (string, []EntityProvenance, error) {
	var payload struct {
		Metadata   JSONBlob `json:"metadata"`
		Teammate   string   `json:"teammate"`
		CommentUID string   `json:"comment_uid"`
	}
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		return "", nil, err
	}
	switch event.Type {
	case "issue.created":
		if event.IssueUID == nil || !uid.Valid(*event.IssueUID) {
			return "", nil, errors.New("creation event missing issue UID")
		}
		handle, _ := IssueTeammate(payload.Metadata)
		return handle, []EntityProvenance{{ProjectUID: event.ProjectUID, Kind: "issue", EntityUID: *event.IssueUID, EventUID: event.EventUID}}, nil
	case "issue.commented":
		if !uid.Valid(payload.CommentUID) {
			return "", nil, errors.New("comment creation missing UID")
		}
		return payload.Teammate, []EntityProvenance{{ProjectUID: event.ProjectUID, Kind: "comment", EntityUID: payload.CommentUID, EventUID: event.EventUID}}, nil
	default:
		return "", nil, nil
	}
}
