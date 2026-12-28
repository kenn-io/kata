package db

// DisplacedRelayReceiptPrefix retains signed proof displaced by a reused root position.
const DisplacedRelayReceiptPrefix = "federation.displaced_receipt."

// DisplacedRelayReceiptKey identifies one retained proof on this replica.
func DisplacedRelayReceiptKey(projectUID, eventUID string) string {
	return DisplacedRelayReceiptPrefix + projectUID + "." + eventUID
}

// DisplacedRelayReceipt keeps creation identity after its receipt is replaced.
type DisplacedRelayReceipt struct {
	Receipt   AttributionReceipt `json:"receipt"`
	Kind      string             `json:"kind"`
	EntityUID string             `json:"entity_uid"`
}
