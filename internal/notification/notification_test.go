package notification

import (
	"encoding/json"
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

func TestUnblockedValueRoundTripsAndRejectsUnsafeRefs(t *testing.T) {
	key := MetadataKey("worker-a")
	for ref, message := range map[string]string{
		"abcd": "No open blockers remain; last blocker closed: abcd",
		"":     "No open blockers remain.",
	} {
		raw, err := MarshalSystem(Unblocked, ref)
		require.NoError(t, err)
		assert.JSONEq(t, `{"from":"system","message":"`+message+`"}`, string(raw))
		got, ok := ParseAutomatic(key, raw)
		require.True(t, ok, message)
		assert.Equal(t, Unblocked, got.Kind)
		assert.Equal(t, ref, got.SourceValue)
	}
	// Only a bare short id is named: never a project-qualified ref.
	for _, ref := range []string{"other-project#abcd", "Team Backend#abcd", "ab cd", "tab\there", "line\nbreak", strings.Repeat("a", 27)} {
		_, err := MarshalSystem(Unblocked, ref)
		require.Error(t, err, ref)
	}
	for _, message := range []string{
		"No open blockers remain; last blocker closed: other-project#abcd",
		"No open blockers remain; last blocker closed: ",
		"No open blockers remain. ",
		"No open blockers remain",
	} {
		raw, err := json.Marshal(Value{From: "system", Message: message})
		require.NoError(t, err)
		_, ok := ParseAutomatic(key, raw)
		assert.False(t, ok, message)
	}
}
