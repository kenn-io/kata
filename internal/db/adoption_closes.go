package db

// ImportedCloseClockLimit separates imported clocks in seconds from local clocks in milliseconds.
// Keep the timestamp in seconds on subsequent adoptions too.
const (
	ImportedCloseClockFloor = 1_000_000_000
	ImportedCloseClockLimit = 10_000_000_000
)

// IsImportedClose identifies historical closes by their clock units.
func IsImportedClose(kind string, physicalMS int64) bool {
	return kind == "issue.closed" && physicalMS >= ImportedCloseClockFloor && physicalMS < ImportedCloseClockLimit
}
