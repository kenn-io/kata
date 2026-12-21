package metadata

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
)

//go:generate go run ./zonenames_gen

var portableZones = strings.Fields(portableZoneNames)

// PortableTimezone reports whether name is UTC or a slash-containing zone in Go's embedded tzdata.
func PortableTimezone(name string) bool {
	_, found := slices.BinarySearch(portableZones, name)
	return found
}

// ValidatePortableWrite rejects host-dependent zones in new metadata values.
func ValidatePortableWrite(key string, raw jsontext.Value) error {
	if string(raw) == "null" || (key != "timezone" && key != "scheduled_on" && key != "deadline_on") {
		return nil
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil
	}
	zone := value
	if key != "timezone" {
		_, zone = SplitScheduleZone(value)
		if zone == "" {
			return nil
		}
	}
	if !PortableTimezone(zone) {
		label := key
		if key != "timezone" {
			label = key + " timezone"
		}
		return fmt.Errorf("%w: %s %q is not a portable IANA time zone; use UTC or an Area/Location name such as America/New_York", ErrInvalidValue, label, zone)
	}
	return nil
}
