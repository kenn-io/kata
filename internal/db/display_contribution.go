package db

import (
	"encoding/json/jsontext"
	"encoding/json/v2"

	"go.kenn.io/kata/internal/teammate"
)

// DisplayContribution reads display attribution without changing routing identity.
// A present native value takes precedence, even when empty or invalid.
func DisplayContribution(kind string, payload []byte) string {
	fields := PayloadMap(payload)
	if raw, present := fields["attributed_teammate"]; present {
		return displayHandle(raw)
	}
	switch kind {
	case "issue.commented":
		return displayHandle(fields["teammate"])
	case "issue.created":
		return displayHandle(PayloadMap(fields["metadata"])["teammate"])
	}
	return ""
}

func displayHandle(raw jsontext.Value) string {
	var value string
	if json.Unmarshal(raw, &value) != nil || teammate.Validate(value) != nil {
		return ""
	}
	return value
}
