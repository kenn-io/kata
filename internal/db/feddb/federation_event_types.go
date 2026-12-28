package feddb

import "go.kenn.io/kata/internal/db"

// CronDefinitionEventTypesSQL is the quoted SQL list of cron definition types.
func CronDefinitionEventTypesSQL() string {
	var names []string
	for _, declared := range db.FederationEventTypes {
		if db.IsCronDefinitionEvent(declared.Name) {
			names = append(names, declared.Name)
		}
	}
	return db.SQLStringList(names)
}

// FederationLinkAffectingEventTypesSQL quotes the link event types for use inside IN (...).
func FederationLinkAffectingEventTypesSQL() string {
	return db.SQLStringList(FederationLinkAffectingEventTypes())
}
