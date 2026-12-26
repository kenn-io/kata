package feddb

import "go.kenn.io/kata/internal/db"

// RelayDeliveryRecordBindingUID names the relay binding a delivery record
// belongs to, or "" for a record that is not a relay delivery row.
func RelayDeliveryRecordBindingUID(record db.ImportRecord) string {
	switch r := record.(type) {
	case *db.RelayOutboxExport:
		return r.BindingUID
	case *db.RelayInboxExport:
		return r.BindingUID
	case *db.RelayCursorExport:
		return r.BindingUID
	}
	return ""
}
