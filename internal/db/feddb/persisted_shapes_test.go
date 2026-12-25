package feddb

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// The relay schema carries no CHECK constraints, so the row shapes it needs
// must be refused by the Go validators every write and import path shares.
// Each case starts from a record that validates and changes one field, so a
// removed check cannot hide behind an unrelated defect in the fixture.
func TestImportRecordsRefuseMalformedRelayShapes(t *testing.T) {
	project := "01HZNQ7VFPK1XGD8R5MABCD4EA"
	binding := "01HZNQ7VFPK1XGD8R5MABCD4EB"
	entity := "01HZNQ7VFPK1XGD8R5MABCD4EC"
	authority := "01HZNQ7VFPK1XGD8R5MABCD4ED"
	parent := int64(7)
	projectID := int64(3)
	hash := strings.Repeat("a", 64)
	public, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	validTeam := func() *db.Team { return &db.Team{UID: project, Name: "reviewers", Revision: 1} }
	validMembership := func() *db.TeamMembership { return &db.TeamMembership{TeamUID: project, Actor: "member"} }
	validPolicy := func() *db.ProjectAccessPolicy {
		return &db.ProjectAccessPolicy{ProjectUID: project, Visibility: "teams", Revision: 2, TeamUIDs: []string{binding}}
	}
	validProvenance := func() *db.EntityProvenance {
		return &db.EntityProvenance{ProjectUID: project, Kind: "issue", EntityUID: entity, EventUID: binding}
	}
	validPin := func() *db.RootKeyPin {
		return &db.RootKeyPin{ProjectUID: project, AuthorityUID: authority, KeyID: db.RootPublicKeyID(public), PublicKey: public}
	}
	validCursor := func() *db.RelayCursorExport {
		return &db.RelayCursorExport{ProjectUID: project, BindingUID: binding, Stream: db.RelayStreamEvent, ResetEpoch: 1, OfferedThrough: 2, AcceptedThrough: 1, EmittedThrough: 2, AcknowledgedThrough: 1}
	}
	validOutbox := func() *db.RelayOutboxExport {
		envelope, err := SealRelayEnvelope(db.RelayEnvelope{
			Version: db.RelayProtocolVersion, BindingUID: binding, ProjectUID: project, AuthorityUID: authority,
			SenderInstanceUID: authority, ReceiverInstanceUID: entity, Epoch: 1, Sequence: 1, Stream: db.RelayStreamEvent,
			Path: []string{authority}, SourceUID: entity, SourceHash: hash, Body: []byte("{}"),
		})
		require.NoError(t, err)
		raw, err := json.Marshal(envelope)
		require.NoError(t, err)
		return &db.RelayOutboxExport{ID: 1, ProjectUID: project, BindingUID: binding, Stream: db.RelayStreamEvent, ResetEpoch: 1, SourceUID: entity, SourceHash: hash, Envelope: string(raw), Emitted: true}
	}
	validRelayEnrollment := func() *db.FederationEnrollmentExport {
		return &db.FederationEnrollmentExport{TokenHash: hash, SpokeInstanceUID: authority, Capabilities: "claim,pull,push", Actor: "member", ProjectID: &projectID, RelayProtocolVersion: db.RelayProtocolVersion, RelayBindingUID: &binding, ParentTokenID: &parent, RelayResetEpoch: 1}
	}
	validLegacyEnrollment := func() *db.FederationEnrollmentExport {
		return &db.FederationEnrollmentExport{TokenHash: hash, SpokeInstanceUID: authority, Capabilities: "pull", Actor: "member", ProjectID: &projectID}
	}

	for name, build := range map[string]func() db.ImportRecord{
		"team without a name":                func() db.ImportRecord { r := validTeam(); r.Name = "   "; return r },
		"team with a short uid":              func() db.ImportRecord { r := validTeam(); r.UID = "short"; return r },
		"team at revision zero":              func() db.ImportRecord { r := validTeam(); r.Revision = 0; return r },
		"membership without an actor":        func() db.ImportRecord { r := validMembership(); r.Actor = " "; return r },
		"policy with unknown visibility":     func() db.ImportRecord { r := validPolicy(); r.Visibility = "private"; return r },
		"policy with teams under all":        func() db.ImportRecord { r := validPolicy(); r.Visibility = "all"; return r },
		"policy at revision zero":            func() db.ImportRecord { r := validPolicy(); r.Revision = 0; return r },
		"creation provenance of a label":     func() db.ImportRecord { r := validProvenance(); r.Kind = "label"; return r },
		"root pin with a short authority":    func() db.ImportRecord { r := validPin(); r.AuthorityUID = "short"; return r },
		"root pin with a mismatched key id":  func() db.ImportRecord { r := validPin(); r.KeyID = hash; return r },
		"cursor accepted beyond offered":     func() db.ImportRecord { r := validCursor(); r.AcceptedThrough = 3; return r },
		"cursor acknowledged beyond emitted": func() db.ImportRecord { r := validCursor(); r.AcknowledgedThrough = 3; return r },
		"cursor with an unknown stream":      func() db.ImportRecord { r := validCursor(); r.Stream = "labels"; return r },
		"cursor at epoch zero":               func() db.ImportRecord { r := validCursor(); r.ResetEpoch = 0; return r },
		"outbox acknowledged before emitted": func() db.ImportRecord { r := validOutbox(); r.Emitted, r.Acknowledged = false, true; return r },
		"outbox with a changed source hash":  func() db.ImportRecord { r := validOutbox(); r.SourceHash = strings.Repeat("b", 64); return r },
		"relay enrollment without a binding": func() db.ImportRecord { r := validRelayEnrollment(); r.RelayBindingUID = nil; return r },
		"relay enrollment without a parent":  func() db.ImportRecord { r := validRelayEnrollment(); r.ParentTokenID = nil; return r },
		"relay enrollment at epoch zero":     func() db.ImportRecord { r := validRelayEnrollment(); r.RelayResetEpoch = -1; return r },
		"legacy enrollment with a binding":   func() db.ImportRecord { r := validLegacyEnrollment(); r.RelayBindingUID = &binding; return r },
		"legacy enrollment serving downstream": func() db.ImportRecord {
			r := validLegacyEnrollment()
			r.RelayServeDownstream = true
			return r
		},
		"enrollment with a future protocol": func() db.ImportRecord { r := validLegacyEnrollment(); r.RelayProtocolVersion = 2; return r },
	} {
		t.Run(name, func(t *testing.T) {
			require.Error(t, db.ValidateImportRecord(build()))
		})
	}
	for _, record := range []db.ImportRecord{validTeam(), validMembership(), validPolicy(), validProvenance(), validPin(), validCursor(), validOutbox(), validRelayEnrollment(), validLegacyEnrollment()} {
		require.NoError(t, db.ValidateImportRecord(record), "%T baseline must validate so each case changes exactly one field", record)
	}
}
