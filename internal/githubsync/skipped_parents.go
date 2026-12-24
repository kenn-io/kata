package githubsync

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"time"

	"go.kenn.io/kata/internal/db"
)

// skippedParentsKey names the list, inside the private provider checkpoint, of
// issue numbers whose GitHub parent link was skipped to avoid a parent cycle.
// Removing the conflicting link in Kata changes nothing on GitHub, so an
// incremental run would never select these children again.
const skippedParentsKey = "skipped_parent_children"

func decodeCheckpoint(config jsontext.Value) (fields, checkpoint map[string]jsontext.Value, err error) {
	if err := json.Unmarshal(config, &fields); err != nil || fields == nil {
		return nil, nil, fmt.Errorf("invalid GitHub sync config container")
	}
	checkpoint = map[string]jsontext.Value{}
	if raw, ok := fields[db.IssueSyncProviderCheckpointKey]; ok {
		if err := json.Unmarshal(raw, &checkpoint); err != nil || checkpoint == nil {
			return nil, nil, fmt.Errorf("invalid GitHub sync checkpoint")
		}
	}
	return fields, checkpoint, nil
}

func skippedParentChildren(config jsontext.Value) ([]int, error) {
	_, checkpoint, err := decodeCheckpoint(config)
	if err != nil {
		return nil, err
	}
	var numbers []int
	if raw, ok := checkpoint[skippedParentsKey]; ok {
		if err := json.Unmarshal(raw, &numbers); err != nil {
			return nil, fmt.Errorf("decode GitHub skipped parents: %w", err)
		}
	}
	return numbers, nil
}

// withSkippedParentChildren returns next with previous's checkpoint and the
// given issue numbers.
func withSkippedParentChildren(previous, next jsontext.Value, numbers []int) (jsontext.Value, error) {
	_, checkpoint, err := decodeCheckpoint(previous)
	if err != nil {
		return nil, err
	}
	fields, _, err := decodeCheckpoint(next)
	if err != nil {
		return nil, err
	}
	delete(checkpoint, skippedParentsKey)
	if len(numbers) > 0 {
		if checkpoint[skippedParentsKey], err = json.Marshal(numbers); err != nil {
			return nil, err
		}
	}
	if fields[db.IssueSyncProviderCheckpointKey], err = json.Marshal(checkpoint, json.Deterministic(true)); err != nil {
		return nil, err
	}
	return json.Marshal(fields, json.Deterministic(true))
}

// finalize records a finished parent backfill and the children whose parent
// link this run skipped. It writes nothing when neither changed.
func (r *adapter) finalize(ctx context.Context, binding db.IssueSyncBinding, config Config, parentData ParentData, backfilled bool, startedAt time.Time, result db.ImportBatchResult) (db.IssueSyncBinding, error) {
	previous, err := skippedParentChildren(binding.Config)
	if err != nil {
		return binding, err
	}
	skipped := previous
	if parentData.Scan == ParentScanComplete || parentData.Scan == ParentScanIncremental {
		reasons := make(map[string]bool)
		for _, item := range result.Items {
			reasons[item.ExternalID] = item.Reason != ""
		}
		skipped = nil
		for number, id := range parentData.ScannedChildIDs {
			if reasons[fmt.Sprintf("issue-id:%d", id)] {
				skipped = append(skipped, number)
			}
		}
		slices.Sort(skipped)
	}
	changed := !slices.Equal(previous, skipped)
	if !backfilled && !changed {
		return binding, nil
	}
	if backfilled {
		config = config.WithParentLinksBackfilled()
	}
	configJSON, err := EncodeConfig(config)
	if err != nil {
		return binding, err
	}
	if changed {
		if configJSON, err = withSkippedParentChildren(binding.Config, configJSON, skipped); err != nil {
			return binding, err
		}
	}
	return r.config.Store.RefreshIssueSyncBinding(ctx, db.IssueSyncBindingUpdateParams{
		BindingID:                 binding.ID,
		DisplayName:               config.DisplayName(),
		Config:                    configJSON,
		StartedAt:                 &startedAt,
		BindingUpdatedAt:          new(binding.UpdatedAt),
		ReplaceProviderCheckpoint: changed,
	})
}
