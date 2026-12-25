package feddb

import (
	"encoding/json/v2"

	"go.kenn.io/kata/internal/db"
)

// EncodeRelaySourceEvent retains payload bytes separately from JSON metadata.
// jsontext.Value reserialization can normalize whitespace; raw bytes preserve
// the source representation across every forwarding hop.
func EncodeRelaySourceEvent(event db.RemoteEvent) ([]byte, error) {
	if _, _, err := db.ValidateRemoteEventContentHash(event); err != nil {
		return nil, err
	}
	payload := []byte(event.Payload)
	event.Payload = nil
	return json.Marshal(struct {
		Event   db.RemoteEvent `json:"event"`
		Payload []byte         `json:"payload"`
	}{event, payload})
}
