package db

import "context"

// SelectReady reads growing prefixes of a stable ready queue. A live lease
// can exclude a candidate, so try each row once until one is taken.
func SelectReady(ctx context.Context, read func(int) ([]Issue, error), try func(Issue) (bool, error)) error {
	for seen, limit := 0, 1; ; seen, limit = limit, limit*2 {
		if err := ctx.Err(); err != nil {
			return err
		}
		issues, err := read(limit)
		if err != nil {
			return err
		}
		for i := seen; i < len(issues); i++ {
			taken, err := try(issues[i])
			if err != nil || taken {
				return err
			}
		}
		if len(issues) < limit {
			return nil
		}
	}
}
