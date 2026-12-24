package notification

import (
	"strings"

	"go.kenn.io/kata/internal/authorname"
	"go.kenn.io/kata/internal/textsafe"
)

// DisplayValue formats sender attribution in a copy of a notification.
func DisplayValue(value Value) Value {
	original := value.From
	value.From = authorname.Display(original)
	if original == value.From || value.Kind == "" || value.Re == "" || !strings.HasPrefix(value.Message, "latest: "+value.Kind+" ") {
		return value
	}
	old := " by " + Address(original, value.Teammate)
	replacement := " by " + Address(value.From, value.Teammate)
	if i := strings.Index(value.Message, old); i >= 0 {
		end := i + len(old)
		if end == len(value.Message) || strings.HasPrefix(value.Message[end:], ": ") {
			value.Message = value.Message[:i] + replacement + value.Message[end:]
		}
	}
	return value
}

// TerminalMessage returns the message of a DisplayValue result for a terminal.
// A generated opening such as "latest: reply c:abc123 by sender" holds the
// sender's name, so it gets the stricter filter for names; the rest is prose.
func TerminalMessage(value Value) string {
	opening := 0
	if strings.HasPrefix(value.Message, "latest: "+value.Kind+" ") {
		by := " by " + Address(value.From, value.Teammate)
		if i := strings.Index(value.Message, by); i >= 0 {
			end := i + len(by)
			if end == len(value.Message) || strings.HasPrefix(value.Message[end:], ": ") {
				opening = end
			}
		}
	}
	return textsafe.Block(value.Message[:opening]) + textsafe.Prose(value.Message[opening:])
}
