package db

// FederationMoveSnapshotEvent exposes a move's document to the existing issue
// validators without modifying the retained event or its hash.
func FederationMoveSnapshotEvent(event RemoteEvent) RemoteEvent {
	if event.Type == "issue.moved" {
		event.Type = "issue.snapshot"
		event.Payload = PayloadMap(event.Payload)["snapshot"]
	}
	return event
}
