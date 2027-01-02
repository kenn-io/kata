package vector

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	kitvec "go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/sqlitevec"
)

// EnsureBuilding registers a generation to fill, unless it is already active.
func (ix *Index) EnsureBuilding(ctx context.Context, key string, gen kitvec.Generation) error {
	return ix.ensureBuilding(ctx, ix.documentStore, key, gen)
}

func (ix *Index) ensureBuilding(ctx context.Context, docs documentStore, key string, gen kitvec.Generation) error {
	if ix.pg != nil && gen.Dimensions > maxPostgresHalfvecDimensions {
		return fmt.Errorf("vector: postgres halfvec dimensions must not exceed %d (got %d)", maxPostgresHalfvecDimensions, gen.Dimensions)
	}
	state, err := ix.generationState(ctx, docs, key)
	if err != nil {
		return err
	}
	if state == string(sqlitevec.StateActive) {
		if ix.pg != nil {
			// Check request authority even when the generation is already active.
			tx, err := ix.pg.beginReconcilerTx(ctx)
			if err != nil {
				return err
			}
			return tx.Rollback()
		}
		return nil
	}
	if err := docs.lifecycle.EnsureGeneration(ctx, key, gen, kitvec.StateBuilding); err != nil {
		return fmt.Errorf("vector: ensure generation %s: %w", key, err)
	}
	return nil
}

// ActiveGeneration returns the key of the generation that serves queries.
func (ix *Index) ActiveGeneration(ctx context.Context) (string, bool, error) {
	if ix.pg != nil {
		return ix.pg.activeGeneration(ctx)
	}
	generation, ok, err := ix.store.ActiveGeneration(ctx)
	return generation.Key, ok, err
}

// CutOver makes key the active generation and reclaims the others.
func (ix *Index) CutOver(ctx context.Context, key string) error {
	backlog, err := ix.Backlog(ctx, key)
	if err != nil {
		return err
	}
	if backlog == 0 {
		if err := ix.lifecycle.Activate(ctx, key); err != nil {
			return err
		}
	} else if err := ix.lifecycle.SetGenerationState(ctx, key, kitvec.StateActive); err != nil {
		return err
	}
	return ix.reclaimOthers(ctx, ix.documentStore, key, backlog != 0)
}

func (ix *Index) reclaimOthers(ctx context.Context, docs documentStore, key string, retire bool) error {
	keys, err := ix.generationKeys(ctx, docs)
	if err != nil {
		return err
	}
	for _, other := range keys {
		if other == key {
			continue
		}
		if retire {
			if err := docs.lifecycle.SetGenerationState(ctx, other, kitvec.StateRetired); err != nil {
				return err
			}
		}
		if err := docs.lifecycle.Reclaim(ctx, other); err != nil {
			return err
		}
	}
	return nil
}

// Backlog counts the documents that key has not embedded yet.
func (ix *Index) Backlog(ctx context.Context, key string) (int64, error) {
	if ix.pg != nil {
		return ix.pg.backlog(ctx, key, "issue_vector", "issue_uid")
	}
	coverage, err := ix.store.Coverage(ctx, key, "")
	return coverage.Backlog, err
}

// Coverage counts the embedded, skipped and waiting documents of key.
func (ix *Index) Coverage(ctx context.Context, key string) (embedded, skipped, backlog int64, err error) {
	if ix.pg != nil {
		return ix.pg.coverage(ctx, key)
	}
	coverage, err := ix.store.Coverage(ctx, key, "")
	return coverage.Embedded, coverage.Skipped, coverage.Backlog, err
}

func (ix *Index) generationState(ctx context.Context, docs documentStore, key string) (string, error) {
	var state string
	query := `SELECT state FROM ` + docs.prefix + `_generations WHERE gen_key = ?`
	if ix.pg != nil {
		query = `SELECT state FROM ` + docs.prefix + `_generations WHERE gen_key = $1`
	}
	err := ix.db.QueryRowContext(ctx, query, key).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("vector: generation state: %w", err)
	}
	return state, nil
}

// lifecycleStore holds the lifecycle operations shared by both kit backends.
type lifecycleStore interface {
	EnsureGeneration(context.Context, string, kitvec.Generation, kitvec.State) error
	SetGenerationState(context.Context, string, kitvec.State) error
	Activate(context.Context, string) error
	Reclaim(context.Context, string) error
}

func (ix *Index) generationKeys(ctx context.Context, docs documentStore) ([]string, error) {
	if ix.pg == nil {
		generations, err := docs.store.Generations(ctx)
		if err != nil {
			return nil, err
		}
		keys := make([]string, 0, len(generations))
		for _, generation := range generations {
			keys = append(keys, generation.Key)
		}
		return keys, nil
	}
	// A retired generation can retain stamps without chunks, or remain after a failed reclaim.
	// #nosec G202 -- docs.prefix is one of the fixed table prefixes from this package; no value is concatenated.
	rows, err := ix.db.QueryContext(ctx, `
		SELECT g.gen_key FROM `+docs.prefix+`_generations g
		WHERE g.state <> 'retired'
		   OR EXISTS (SELECT 1 FROM `+docs.prefix+`_stamps s WHERE s.generation_id = g.id)`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}
