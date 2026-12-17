package db

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateRecurrenceTemplateValidatesReservedMetadata(t *testing.T) {
	err := ValidateRecurrenceTemplate("Review", jsontext.Value(`{"timezone":"Not/AZone"}`))
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalidRecurrence)
	assert.Contains(t, err.Error(), `template_metadata "timezone"`)

	assert.NoError(t, ValidateRecurrenceTemplate(
		"Review",
		jsontext.Value(`{"timezone":"America/New_York","custom":{"enabled":true}}`),
	))
}

func TestComposeRecurrenceIssueMetadataStampsScheduleTimezone(t *testing.T) {
	value, err := ComposeRecurrenceIssueMetadata(
		jsontext.Value(`{"kind":"weekly","timezone":"Not/AZone","scheduled_on":"not-a-date"}`),
		"2026-05-18",
		"America/New_York",
	)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"kind":"weekly",
		"scheduled_on":"2026-05-18",
		"timezone":"America/New_York"
	}`, string(value))
}

func TestComposeRecurrenceIssueMetadataDefensivelyRejectsInvalidReservedValue(t *testing.T) {
	_, err := ComposeRecurrenceIssueMetadata(
		jsontext.Value(`{"deadline_on":"not-a-date"}`),
		"2026-05-18",
		"America/New_York",
	)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalidRecurrence)
}

func TestRecurrencePRState(t *testing.T) {
	saved := jsontext.Value(`{"work.pr_state":"approved","work.attention":"ok"}`)
	assert.NoError(t, ValidateRecurrenceTemplatePatch("Review", saved, nil))
	assert.ErrorIs(t, ValidateRecurrenceTemplatePatch("Review", saved, &saved), ErrInvalidRecurrence)
	value, err := ComposeRecurrenceIssueMetadata(saved, "2026-11-23", "UTC")
	require.NoError(t, err)
	assert.JSONEq(t, `{"work.attention":"ok","scheduled_on":"2026-11-23","timezone":"UTC"}`, string(value))
	assert.JSONEq(t, `{"work.pr_state":"approved","work.attention":"ok"}`, string(saved))
	value, err = ComposeRecurrenceIssueMetadata(jsontext.Value(`{"work.pr_state":"open","work.attention":"working"}`), "2026-11-23", "UTC")
	require.NoError(t, err)
	assert.JSONEq(t, `{"work.pr_state":"open","scheduled_on":"2026-11-23","timezone":"UTC"}`, string(value))
}

func TestComposeRecurrenceMetadataPreservesLegacyAttention(t *testing.T) {
	value, err := ComposeRecurrenceIssueMetadata(jsontext.Value(`{"work.attention":"stuck"}`), "2026-11-23", "UTC")
	require.NoError(t, err)
	assert.JSONEq(t, `{"work.attention":"stuck","scheduled_on":"2026-11-23","timezone":"UTC"}`, string(value))
}

func TestRecurrenceKeepsStoredTimezone(t *testing.T) {
	saved := jsontext.Value(`{"timezone":"EST"}`)
	require.NoError(t, ValidateRecurrenceTemplatePatch("Review", saved, nil))
	require.NoError(t, ValidateRecurrenceTemplate("Review", saved))
	require.NoError(t, ValidateRecurrenceTemplatePatch("Review", saved, &saved))
	bad := jsontext.Value(`{"timezone":"Not/AZone"}`)
	require.ErrorIs(t, ValidateRecurrenceTemplatePatch("Review", bad, nil), ErrInvalidRecurrence)
	_, err := ComposeRecurrenceIssueMetadata(saved, "2026-05-18", "Not/AZone")
	require.ErrorIs(t, err, ErrInvalidRecurrence)
	empty, err := ComposeRecurrenceIssueMetadata(saved, "2026-05-18", "")
	require.NoError(t, err)
	assert.JSONEq(t, `{"scheduled_on":"2026-05-18","timezone":""}`, string(empty))
	value, err := ComposeRecurrenceIssueMetadata(saved, "2026-05-18", "EST")
	require.NoError(t, err)
	assert.JSONEq(t, `{"scheduled_on":"2026-05-18","timezone":"EST"}`, string(value))
}

func TestValidateRecurrenceTemplatePatchSkipsSavedLegacyAttention(t *testing.T) {
	assert.ErrorIs(t, ValidateRecurrenceTemplatePatch("Review", jsontext.Value(`{"work.attention":"working","someday":"yes"}`), nil), ErrInvalidRecurrence)
}
