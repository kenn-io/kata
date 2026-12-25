package feddb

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

type fullMaterializer interface {
	MaterializeFederatedProject(context.Context, int64) error
}

type fullOnlyProbe struct{ fullMaterializer }

func TestMaterializeFederatedEventsDispatch(t *testing.T) {
	failure := errors.New("materialization failed")
	for _, tc := range []struct {
		name   string
		scoped bool
		want   string
	}{
		{"scoped candidates", true, "scoped"},
		{"unsupported backend", false, "full"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &materializeProbe{err: failure}
			var store fullMaterializer = fullOnlyProbe{p}
			if tc.scoped {
				store = p
			}
			uids := []string{"already-stored", "new-candidate"}
			err := MaterializeFederatedEvents(t.Context(), store, 42, uids)
			require.ErrorIs(t, err, failure)
			require.Equal(t, tc.want, p.method)
			require.EqualValues(t, 42, p.projectID)
			if tc.want == "scoped" {
				require.Equal(t, uids, p.uids)
			}
		})
	}
}
