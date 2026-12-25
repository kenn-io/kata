package feddb

import "go.kenn.io/kata/internal/db"

// RelayResetBootstrapMetadataKey names the bootstrap-reset marker for one
// downstream enrollment of a project.
func RelayResetBootstrapMetadataKey(projectUID, bindingUID string) string {
	return db.RelayResetBootstrapMetadataPrefix + projectUID + "." + bindingUID
}

// RelayDeliverySupersedable reports whether a forwarded checkpoint may stand
// in for an unacknowledged downstream delivery, or the delivery may simply
// stay owed. Artifact offers are reseeded from the installed projection and
// receipts are root-issued and stay owed, so neither blocks. Event deliveries
// block unless the root already accepted their source, through a retained
// receipt or a receipt in the checkpoint being installed.
func RelayDeliverySupersedable(stream, sourceUID, sourceHash string, hasReceipt bool, rootAccepted map[string]string) bool {
	if stream == db.RelayStreamArtifact || stream == db.RelayStreamReceipt {
		return true
	}
	return hasReceipt || rootAccepted[sourceUID] == sourceHash
}
