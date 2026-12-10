package cron

import (
	"encoding/json/v2"
	"fmt"
)

// ParseBundle strictly decodes one bounded archive; import applies write rules later.
func ParseBundle(input []byte) (Bundle, error) {
	return parseBundle(input, BundleLimit)
}

func parseBundle(input []byte, limit int) (Bundle, error) {
	var b Bundle
	if len(input) > limit {
		return b, invalid("bundle exceeds size limit")
	}
	if err := json.Unmarshal(input, &b, json.RejectUnknownMembers(true)); err != nil {
		return b, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if b.Jobs == nil || b.Workflows == nil {
		return b, invalid("bundle jobs and workflows must be arrays")
	}
	return b, b.validate(BundleMaxDefinitions, limit)
}
