package crondb

import "go.kenn.io/kata/internal/db"

// History preserves retained envelope fields without reapplying current
// authoring rules; identity and clock checks still place it in fold order.
func parseCronDefinitionEventForHistory(e db.FoldEvent) (db.CronDefinitionEvent, db.CronDefinition, error) {
	return db.ParseCronDefinitionEnvelope(e, false)
}

// ValidateAcceptedCronEvent checks cron history that a hub or a backup already
// accepted: the envelope and a strict decode, without re-applying today's
// rules to documents written under older ones. A pull or a restore must not
// fail because a rule was tightened after the history was written.
func ValidateAcceptedCronEvent(event db.RemoteEvent) error {
	return db.ValidateCronEvent(event, false, false)
}
