package notification

import (
	"encoding/json"
	"encoding/json/jsontext"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecipientAndMetadataKeyKeepExistingInboxAddressContract(t *testing.T) {
	recipient, err := NormalizeRecipient(" coordinator/worker-a ")
	require.NoError(t, err)
	assert.Equal(t, "coordinator/worker-a", recipient)
	assert.Equal(t, "notify.Y29vcmRpbmF0b3Ivd29ya2VyLWE", MetadataKey(recipient))

	for _, raw := range []string{"", " \t", "worker\nname", "worker\u200bname", strings.Repeat("x", 129)} {
		_, err := NormalizeRecipient(raw)
		require.Error(t, err, raw)
	}
}

func TestSystemValueUsesOrdinaryNotificationJSON(t *testing.T) {
	raw, err := MarshalSystem(Scheduled, "2026-09-16T09:00")
	require.NoError(t, err)
	assert.JSONEq(t,
		`{"from":"system","message":"Scheduled date reached: 2026-09-16T09:00"}`,
		string(raw),
	)

	raw, err = MarshalSystem(Deadline, "2026-09-16")
	require.NoError(t, err)
	assert.JSONEq(t,
		`{"from":"system","message":"Deadline reached: 2026-09-16"}`,
		string(raw),
	)
}

func TestParseAutomaticRequiresTheCompleteCanonicalShape(t *testing.T) {
	key := MetadataKey("coordinator/worker-a")
	valid := []struct {
		raw  string
		kind Kind
		date string
	}{
		{`{"from":"system","message":"Scheduled date reached: 2026-09-16T09:00"}`, Scheduled, "2026-09-16T09:00"},
		{`{"message":"Deadline reached: 2026-09-16","from":"system"}`, Deadline, "2026-09-16"},
	}
	for _, test := range valid {
		got, ok := ParseAutomatic(key, json.RawMessage(test.raw))
		require.True(t, ok)
		assert.Equal(t, "coordinator/worker-a", got.Recipient)
		assert.Equal(t, test.kind, got.Kind)
		assert.Equal(t, test.date, got.SourceValue)
	}

	lookalikes := []string{
		`{"from":"operator","message":"Scheduled date reached: 2026-09-16"}`,
		`{"from":"system","teammate":"worker-a","message":"Scheduled date reached: 2026-09-16"}`,
		`{"from":"system","message":"Scheduled date reached: 2026-09-16","extra":true}`,
		`{"from":"system","message":"Scheduled date reached: tomorrow"}`,
		`{"from":"system","message":"Scheduled date reached: 2026-09-16 "}`,
		`{"from":"system","message":"scheduled date reached: 2026-09-16"}`,
		`{"from":"system","message":"Deadline reached: 2026-09-16T09:00+01:00"}`,
	}
	for _, raw := range lookalikes {
		_, ok := ParseAutomatic(key, json.RawMessage(raw))
		assert.False(t, ok, raw)
	}
	_, ok := ParseAutomatic("notify.not-base64!", json.RawMessage(valid[0].raw))
	assert.False(t, ok)
}

func TestUnblockedRequestListsItsBlockers(t *testing.T) {
	key := MetadataKey("worker-a")
	const first, second = "01ARZ3NDEKTSV4RRFFQ69G5FA1", "01ARZ3NDEKTSV4RRFFQ69G5FA2"
	raw, err := MarshalSystem(Unblocked, first+","+second)
	require.NoError(t, err)
	assert.JSONEq(t, `{"from":"system","message":"No open blockers remain.","blockers":["`+first+`","`+second+`"]}`, string(raw))
	got, ok := ParseAutomatic(key, raw)
	require.True(t, ok)
	assert.Equal(t, Automatic{Recipient: "worker-a", Kind: Unblocked, SourceValue: first + "," + second}, got)
	assert.Equal(t, []string{first, second}, IssueReferences(raw))

	// A blocker in another project is marked first, without its UID.
	raw, err = MarshalSystem(Unblocked, OtherProjectBlocker+","+first)
	require.NoError(t, err)
	got, ok = ParseAutomatic(key, raw)
	require.True(t, ok)
	assert.Equal(t, OtherProjectBlocker+","+first, got.SourceValue)
	assert.Equal(t, []string{OtherProjectBlocker, first}, IssueReferences(raw))

	// The message names no blocker, and an unblock request lists at least one.
	for _, source := range []string{"", "abcd", second + "," + first, first + "," + first, first + "," + OtherProjectBlocker, OtherProjectBlocker + "," + OtherProjectBlocker} {
		_, err = MarshalSystem(Unblocked, source)
		require.Error(t, err, source)
	}
	for _, slot := range []string{
		`{"from":"system","message":"No open blockers remain. ","blockers":["` + first + `"]}`,
		`{"from":"system","message":"No open blockers remain"}`,
		`{"from":"system","message":"No open blockers remain."}`,
		`{"from":"system","message":"No open blockers remain.","blockers":[]}`,
		`{"from":"system","message":"Deadline reached: 2026-09-16","blockers":["` + first + `"]}`,
	} {
		_, ok := ParseAutomatic(key, jsontext.Value(slot))
		assert.False(t, ok, slot)
	}
	assert.Equal(t, []string{"<invalid>"}, IssueReferences(jsontext.Value(`{"blockers":"`+first+`"}`)))
}

// A move event carries the moved issue's metadata in its snapshot, so reads
// must see its notification slots as they see an issue.snapshot's.
func TestWalkEventPayloadVisitsMoveSnapshotSlots(t *testing.T) {
	payload := jsontext.Value(`{"snapshot":{"metadata":{"notify.d29ya2Vy":{"from":"lead","message":"private"}}},"to_project_uid":"p"}`)
	projected, err := WalkEventPayload(payload, "issue.moved", func(jsontext.Value) (bool, error) { return false, nil })
	require.NoError(t, err)
	assert.NotContains(t, string(projected), "private")
	assert.Contains(t, string(projected), "to_project_uid")
}
