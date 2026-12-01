package db

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

type materializeProbe struct {
	method    string
	projectID int64
	uids      []string
	err       error
}

func (p *materializeProbe) MaterializeFederatedProject(_ context.Context, projectID int64) error {
	p.method, p.projectID = "full", projectID
	return p.err
}

func (p *materializeProbe) MaterializeFederatedEvents(_ context.Context, projectID int64, uids []string) error {
	p.method, p.projectID, p.uids = "scoped", projectID, uids
	return p.err
}

type fullOnlyProbe struct {
	full interface {
		MaterializeFederatedProject(context.Context, int64) error
	}
}

func TestMaterializeFederatedEventsDispatch(t *testing.T) {
	failure := errors.New("materialization failed")
	for _, tc := range []struct {
		name      string
		scoped    bool
		forceFull bool
		want      string
	}{
		{"scoped candidates", true, false, "scoped"},
		{"unsupported backend", false, false, "full"},
		{"forced rebuild", true, true, "full"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &materializeProbe{err: failure}
			var scoped any = fullOnlyProbe{full: p}
			if tc.scoped {
				scoped = p
			}
			if tc.forceFull {
				scoped = nil
			}
			uids := []string{"already-stored", "new-candidate"}
			err := MaterializeFederatedEvents(t.Context(), scoped, p, 42, uids)
			require.ErrorIs(t, err, failure)
			require.Equal(t, tc.want, p.method)
			require.EqualValues(t, 42, p.projectID)
			if tc.want == "scoped" {
				require.Equal(t, uids, p.uids)
			}
		})
	}
}
