package metadata

import (
	"encoding/json/jsontext"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 26-char ULIDs from the Crockford alphabet.
const goodULID1 = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
const goodULID2 = "01ARZ3NDEKTSV4RRFFQ69G5FAW"

func TestValidateWorkEnums(t *testing.T) {
	for _, tc := range []struct {
		key            string
		valid, invalid []string
		message        string
	}{
		{"work.attention", []string{`"ok"`, `"needs-human"`, `"stuck"`}, []string{`"working"`, `"\"needs-human\""`, `"open"`}, "ok, needs-human, stuck"},
		{"work.pr_state", []string{`"open"`, `"merged"`, `"closed"`}, []string{`"draft"`, `"queued"`, `"approved"`, `"OPEN"`, `" merged"`, `"ok"`}, "open, merged, closed"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			for _, raw := range tc.valid {
				assert.NoError(t, ValidateCreateValue(IssueRegistry, tc.key, jsontext.Value(raw)))
				assert.NoError(t, Validate(IssueRegistry, tc.key, jsontext.Value(raw)))
			}
			assert.NoError(t, Validate(IssueRegistry, tc.key, jsontext.Value(`null`)))
			want := "invalid value: " + tc.key + " must be one of " + tc.message
			for _, raw := range append(tc.invalid, `""`, `true`, `42`, `{}`, `[]`) {
				err := Validate(IssueRegistry, tc.key, jsontext.Value(raw))
				require.ErrorIs(t, err, ErrInvalidValue, raw)
				assert.EqualError(t, err, want, raw)
			}
			for _, raw := range []string{`null`, ``} {
				err := ValidateCreateValue(IssueRegistry, tc.key, jsontext.Value(raw))
				require.ErrorIs(t, err, ErrInvalidValue)
				assert.EqualError(t, err, want)
			}
		})
	}
}

// TestValidateCreateValue_RejectsNullAndEmpty pins the create-time rule that a
// null or empty value is a caller error (nothing to clear at creation), and
// that the rejection wraps ErrInvalidValue so handlers map it to a 400.
func TestValidateCreateValue_RejectsNullAndEmpty(t *testing.T) {
	for _, raw := range []jsontext.Value{jsontext.Value(`null`), jsontext.Value(``)} {
		err := ValidateCreateValue(IssueRegistry, "scheduled_on", raw)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrInvalidValue)
		assert.Contains(t, err.Error(), "null values are not allowed at creation")
	}
}

// TestValidateCreateValue_DelegatesToValidate pins that non-null values flow
// through Validate: reserved keys are type-checked, unknown keys pass opaquely.
func TestValidateCreateValue_DelegatesToValidate(t *testing.T) {
	assert.NoError(t, ValidateCreateValue(IssueRegistry, "scheduled_on", jsontext.Value(`"2026-05-20"`)))
	err := ValidateCreateValue(IssueRegistry, "scheduled_on", jsontext.Value(`"not-a-date"`))
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalidValue)
	assert.NoError(t, ValidateCreateValue(IssueRegistry, "weird_consumer_field", jsontext.Value(`"hi"`)))
}

func TestValidateScheduleValues(t *testing.T) {
	for _, key := range []string{"scheduled_on", "deadline_on"} {
		t.Run(key, func(t *testing.T) {
			assert.NoError(t, Validate(IssueRegistry, key, jsontext.Value(`"2026-05-20"`)))
			assert.NoError(t, Validate(IssueRegistry, key, jsontext.Value(`"2026-05-20T15:30"`)))
			assert.NoError(t, Validate(IssueRegistry, key, jsontext.Value(`"2026-05-20T15:30:45"`)))
			assert.NoError(t, Validate(IssueRegistry, key, jsontext.Value(`"2026-05-20T22:30:00Z"`)))
			assert.NoError(t, Validate(IssueRegistry, key, jsontext.Value(`"2026-05-20[Europe/Paris]"`)))
			assert.NoError(t, Validate(IssueRegistry, key, jsontext.Value(`"2026-05-20T15:30[Asia/Tokyo]"`)))
			assert.Error(t, Validate(IssueRegistry, key, jsontext.Value(`"2026-05-20[Local]"`)))
			assert.Error(t, Validate(IssueRegistry, key, jsontext.Value(`"2026-05-20[Invalid/Zone]"`)))
			assert.Error(t, Validate(IssueRegistry, key, jsontext.Value(`"2026-05-20T22:30:00Z[Europe/Paris]"`)))
			assert.Error(t, Validate(IssueRegistry, key, jsontext.Value(`"2026-05-20T15:30:00-07:00"`)))
			assert.Error(t, Validate(IssueRegistry, key, jsontext.Value(`"not-a-date"`)))
			assert.Error(t, Validate(IssueRegistry, key, jsontext.Value(`"2026-13-01"`)))
			assert.Error(t, Validate(IssueRegistry, key, jsontext.Value(`123`)))
		})
	}
}

func TestValidateBool(t *testing.T) {
	assert.NoError(t, Validate(IssueRegistry, "someday", jsontext.Value(`true`)))
	assert.NoError(t, Validate(IssueRegistry, "someday", jsontext.Value(`false`)))
	assert.Error(t, Validate(IssueRegistry, "someday", jsontext.Value(`"true"`)))
}

func TestValidateChecklist(t *testing.T) {
	good := jsontext.Value(fmt.Sprintf(`[
		{"id":%q,"text":"draft","done":false},
		{"id":%q,"text":"ship","done":true}
	]`, goodULID1, goodULID2))
	assert.NoError(t, Validate(IssueRegistry, "checklist", good))

	badULID := jsontext.Value(`[{"id":"oops","text":"t","done":false}]`)
	assert.Error(t, Validate(IssueRegistry, "checklist", badULID))

	missingText := jsontext.Value(fmt.Sprintf(`[{"id":%q,"done":false}]`, goodULID1))
	assert.Error(t, Validate(IssueRegistry, "checklist", missingText))
}

func TestValidateChecklist_MissingDoneRejected(t *testing.T) {
	// Item has id and text but no "done" field — must be rejected.
	noDone := jsontext.Value(fmt.Sprintf(`[{"id":%q,"text":"x"}]`, goodULID1))
	err := Validate(IssueRegistry, "checklist", noDone)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalidValue)
	assert.Contains(t, err.Error(), "done required")
}

func TestValidateTimezone(t *testing.T) {
	for _, zone := range []string{"UTC", "America/New_York", "Etc/GMT+5", "US/Eastern"} {
		assert.NoError(t, Validate(IssueRegistry, "timezone", jsontext.Value(fmt.Sprintf("%q", zone))), zone)
	}
	for _, zone := range []string{"", "Local", "EST", "Japan", "GMT", "CET", "EST5EDT", "+01:00", "NotAReal/Zone", "./UTC"} {
		err := Validate(IssueRegistry, "timezone", jsontext.Value(fmt.Sprintf("%q", zone)))
		assert.ErrorIs(t, err, ErrInvalidValue, zone)
	}
}

// TestValidate_UnknownKeysAcceptedOpaquely covers the contract that anything
// not in the registry is accepted as a pass-through value: the daemon does
// not enforce a closed metadata schema. Consumers can write their own keys
// (UI hints, application-specific data) without coordinating a daemon
// release.
func TestValidate_UnknownKeysAcceptedOpaquely(t *testing.T) {
	assert.NoError(t, Validate(IssueRegistry, "definitely_not_a_key", jsontext.Value(`null`)))
	assert.NoError(t, Validate(IssueRegistry, "weird_consumer_field", jsontext.Value(`"hi"`)))
	assert.NoError(t, Validate(IssueRegistry, "extra_bag", jsontext.Value(`{"a":1,"b":[true]}`)))
	assert.NoError(t, Validate(ProjectRegistry, "sidebar_order", jsontext.Value(`"first"`)),
		"a previously reserved key now behaves like any unknown key")
}

func TestValidateNullClears(t *testing.T) {
	assert.NoError(t, Validate(IssueRegistry, "timezone", jsontext.Value(`null`)))
	assert.NoError(t, Validate(IssueRegistry, "scheduled_on", jsontext.Value(`null`)))
	assert.NoError(t, Validate(IssueRegistry, "checklist", jsontext.Value(`null`)))
}

// TestValidate_AllErrorsWrapErrInvalidValue locks in the invariant that every
// reserved-key validator failure is detectable via errors.Is(err,
// ErrInvalidValue). Handlers translate this to a 400 response; if a validator
// returns a plain error, invalid client input falls through to a 500.
func TestValidate_AllErrorsWrapErrInvalidValue(t *testing.T) {
	cases := []struct {
		name     string
		registry map[string]Entry
		key      string
		raw      jsontext.Value
	}{
		{"date_wrong_type", IssueRegistry, "scheduled_on", jsontext.Value(`123`)},
		{"date_malformed", IssueRegistry, "scheduled_on", jsontext.Value(`"not-a-date"`)},
		{"bool_wrong_type", IssueRegistry, "someday", jsontext.Value(`"yes"`)},
		{"timezone_wrong_type", IssueRegistry, "timezone", jsontext.Value(`123`)},
		{"timezone_bogus", IssueRegistry, "timezone", jsontext.Value(`"Not/Real"`)},
		{"project_string_wrong_type", ProjectRegistry, "area", jsontext.Value(`123`)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := Validate(c.registry, c.key, c.raw)
			assert.ErrorIs(t, err, ErrInvalidValue,
				"validator must wrap ErrInvalidValue so handlers map to 400")
		})
	}
}
