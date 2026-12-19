package client

import (
	"strconv"
	"strings"
)

// APIVersionAtLeast compares the three numeric parts of daemon API versions,
// ignoring development and build suffixes. Invalid versions never qualify.
func APIVersionAtLeast(reported, required string) (atLeast, valid bool) {
	reportedParts, ok := parseAPIVersion(reported)
	if !ok {
		return false, false
	}
	requiredParts, ok := parseAPIVersion(required)
	if !ok {
		return false, false
	}
	for i := range reportedParts {
		if reportedParts[i] != requiredParts[i] {
			return reportedParts[i] > requiredParts[i], true
		}
	}
	return true, true
}

func parseAPIVersion(value string) ([3]int, bool) {
	var out [3]int
	value = strings.TrimSpace(value)
	if suffix := strings.IndexAny(value, "-+"); suffix >= 0 {
		value = value[:suffix]
	}
	parts := strings.Split(value, ".")
	if len(parts) != len(out) {
		return out, false
	}
	for i, part := range parts {
		parsed, err := strconv.Atoi(part)
		if err != nil || parsed < 0 {
			return out, false
		}
		out[i] = parsed
	}
	return out, true
}
