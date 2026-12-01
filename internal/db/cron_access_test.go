package db

import (
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/uid"
	"hegel.dev/go/hegel"
)

// Only a missing row has default authority. Present documents must be strict,
// versioned, canonical, and validated in both directions.
func TestDecodeCronAccessPolicy(t *testing.T) {
	project, err := uid.New()
	require.NoError(t, err)
	hegel.Test(t, func(ht *hegel.T) {
		revision := hegel.Draw(ht, hegel.Integers(1, math.MaxInt))
		raw := fmt.Sprintf(`{"version":1,"revision":%d,"define":{"mode":"any","team_uids":[]},"observe":{"mode":"teams","team_uids":[]}}`, revision)
		got, err := DecodeCronAccessPolicy(project, []byte(raw))
		require.NoError(ht, err)
		require.Equal(ht, int64(revision), got.Revision)
		require.Equal(ht, project, got.ProjectUID)
		require.Equal(ht, "any", got.Define.Mode)
		require.Equal(ht, "teams", got.Observe.Mode)
	}, hegel.WithDatabase(t.TempDir()))
	// The last valid revision must stay readable; only advancing it is forbidden.
	// State it explicitly rather than depending on the generated domain.
	raw := fmt.Sprintf(`{"version":1,"revision":%d,"define":{"mode":"any","team_uids":[]},"observe":{"mode":"any","team_uids":[]}}`, int64(math.MaxInt64))
	got, err := DecodeCronAccessPolicy(project, []byte(raw))
	require.NoError(t, err)
	require.Equal(t, int64(math.MaxInt64), got.Revision)
	for _, raw := range []string{
		`null`, `{}`,
		// The next six cases state every grant list and are valid except for the
		// one member they name, so only that validation can reject each.
		`{"version":2,"revision":1,"define":{"mode":"any","team_uids":[]},"observe":{"mode":"any","team_uids":[]}}`,
		`{"version":1,"revision":0,"define":{"mode":"any","team_uids":[]},"observe":{"mode":"any","team_uids":[]}}`,
		`{"version":1,"revision":1,"define":{"mode":"unknown","team_uids":[]},"observe":{"mode":"any","team_uids":[]}}`,
		`{"version":1,"revision":1,"define":{"mode":"teams","team_uids":["invalid"]},"observe":{"mode":"any","team_uids":[]}}`,
		`{"version":1,"revision":1,"define":{"mode":"any","team_uids":[]},"observe":{"mode":"any","team_uids":[]},"extra":true}`,
		`{"version":1,"version":1,"revision":1,"define":{"mode":"any","team_uids":[]},"observe":{"mode":"any","team_uids":[]}}`,
		// A present document must state every grant list. A missing or null list
		// must fail closed instead of becoming an empty, unrestricted grant.
		`{"version":1,"revision":1,"define":{"mode":"any"},"observe":{"mode":"any"}}`,
		`{"version":1,"revision":1,"define":{"mode":"any","team_uids":null},"observe":{"mode":"any","team_uids":[]}}`,
		`{"version":1,"revision":1,"define":{"mode":"any","team_uids":[]},"observe":{"mode":"any"}}`,
		`{"version":1,"revision":1,"define":{"mode":"teams"},"observe":{"mode":"any","team_uids":[]}}`,
		`{"version":1,"revision":1,"define":{"mode":"any","team_uids":[]}}`,
		`{"version":1,"revision":1,"observe":{"mode":"any","team_uids":[]}}`,
		`{"version":1,"define":{"mode":"any","team_uids":[]},"observe":{"mode":"any","team_uids":[]}}`,
	} {
		_, err := DecodeCronAccessPolicy(project, []byte(raw))
		require.Error(t, err, raw)
	}
}
