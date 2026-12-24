package notification

import "strings"

// InboxFields is the shared display projection of an authorized notification.
// Re remains the stable comment UID; handle is its current display handle.
type InboxFields struct {
	From, FromAddress, Teammate, Message, Re, Kind string
	Broadcast                                      bool
}

// FormatInboxReply refreshes a parsed notification's reply handle without
// discarding its routable sender identity.
func FormatInboxReply(value Value, handle string) Value {
	if value.Kind != "" && value.Re != "" {
		if handle == "" {
			handle = value.Re
		}
		by := " by " + Address(value.From, value.Teammate)
		note := "latest: " + value.Kind + " " + handle + by
		if !strings.HasPrefix(value.Message, "latest: "+value.Kind) {
			note += ": " + value.Message
		} else if _, text, found := strings.Cut(value.Message, by+": "); found {
			note += ": " + text
		}
		value.Message = note
	}
	return value
}

// ProjectInbox formats an authorized, already parsed notification for display.
func ProjectInbox(value Value, handle string) InboxFields {
	address := Address(value.From, value.Teammate)
	value = DisplayValue(FormatInboxReply(value, handle))
	return InboxFields{From: value.From, FromAddress: address, Teammate: value.Teammate, Message: value.Message, Re: value.Re, Kind: value.Kind, Broadcast: value.Broadcast}
}
