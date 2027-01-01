package db

import (
	"encoding/json/jsontext"

	"go.kenn.io/kata/internal/metadata"
)

// MergeProjectMetadata splits the source project's metadata for a project
// merge. copied holds the values the target takes over because it has none.
// dropped holds the values that end with the source: those the target already
// answers differently, and daemon policy that ordinary metadata writes may not
// set. Cron discard cutoffs are in neither map, because the merge folds them
// into one cutoff for each moved job. Run on the source and the merged target,
// dropped names what the merge lost.
func MergeProjectMetadata(source, target JSONBlob) (copied, dropped map[string]jsontext.Value, err error) {
	cleanSource, _, err := StripLegacyInboxRole(source)
	if err != nil {
		return nil, nil, err
	}
	cleanTarget, _, err := StripLegacyInboxRole(target)
	if err != nil {
		return nil, nil, err
	}
	diff, err := metadata.Diff(jsontext.Value(cleanSource), jsontext.Value(cleanTarget))
	if err != nil {
		return nil, nil, err
	}
	copied, dropped = map[string]jsontext.Value{}, map[string]jsontext.Value{}
	for key, change := range diff {
		switch {
		case change.From == nil || cronPassoverKey(key):
			continue
		case change.To != nil || CronControlKey(key) || key == ProjectEmbeddingMetadataKey:
			dropped[key] = change.From
		default:
			copied[key] = change.From
		}
	}
	return copied, dropped, nil
}
