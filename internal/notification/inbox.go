package notification

import "strings"

// InboxFields is the shared display projection of an authorized notification.
// Re remains the stable comment UID; handle is its current display handle.
type InboxFields struct {
	From, FromAddress, Teammate, Message, Re, Kind string
	Broadcast                                      bool
}

// ProjectInbox formats a stored request after its references have been checked.
// Callers may pass an empty handle when the reference cannot be resolved.
func ProjectInbox(raw any, handle string) (InboxFields, bool) {
	value, ok := ParseValue(raw)
	if !ok {
		return InboxFields{}, false
	}
	address := Address(value.From, value.Teammate)
	if value.Kind != "" && value.Re != "" {
		if handle == "" {
			handle = value.Re
		}
		note := "latest: " + value.Kind + " " + handle + " by " + address
		if !strings.HasPrefix(value.Message, "latest: ") {
			note += ": " + value.Message
		}
		value.Message = note
	}
	value = DisplayValue(value)
	return InboxFields{From: value.From, FromAddress: address, Teammate: value.Teammate, Message: value.Message, Re: value.Re, Kind: value.Kind, Broadcast: value.Broadcast}, true
}
