//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package notionsync

import (
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

// Contract: custom option names and array order do not confer completion.
func TestStatusMembershipWithGeneratedWorkflowOptions(t *testing.T) {
	type workflowOption struct {
		role int
		name string
	}
	generated := hegel.Composite(func(tc hegel.TestCase) workflowOption {
		return workflowOption{role: hegel.Draw(tc, hegel.Integers(0, 2)), name: hegel.Draw(tc, hegel.Text())}
	})
	hegel.Test(t, func(ht *hegel.T) {
		ds := groupSchema()
		p := &ds.Properties[1]
		p.Options = nil
		for i := range p.Groups {
			p.Groups[i].OptionIDs = nil
		}
		// Lists alone favors short workflows, so draw the length.
		count := hegel.Draw(ht, hegel.Integers(2, 40))
		options := hegel.Draw(ht, hegel.Lists(generated).MinSize(count).MaxSize(count))
		// The first two options pin the roles every workflow needs.
		options[0].role, options[1].role = 0, 2
		for i, option := range options {
			id := "option-" + strconv.Itoa(i)
			p.Options = append(p.Options, Option{ID: id, Name: option.name})
			// group fixture order is Complete, In progress, To-do.
			p.Groups[2-option.role].OptionIDs = append(p.Groups[2-option.role].OptionIDs, id)
		}
		if hegel.Draw(ht, hegel.Booleans()) {
			slices.Reverse(p.Options)
		}
		if hegel.Draw(ht, hegel.Booleans()) {
			slices.Reverse(p.Groups)
		}
		c, err := ResolveConfig(ds, Selectors{StatusSync: "two-way"}, "")
		require.NoError(ht, err)
		resolved, err := ResolveStatusSchema(c, ds)
		require.NoError(ht, err)
		for i, option := range options {
			want := "open"
			if option.role == 2 {
				want = "closed"
			}
			got, err := resolved.Classify(new("option-" + strconv.Itoa(i)))
			require.NoError(ht, err)
			require.Equal(ht, want, got)
		}
	})
}

func TestGeneratedOverlappingMembershipRejects(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		ds := groupSchema()
		id := "opaque-" + hegel.Draw(ht, hegel.Text())
		ds.Properties[1].Options[3].ID = id
		ds.Properties[1].Groups[0].OptionIDs[1] = id
		ds.Properties[1].Groups[2].OptionIDs = append(ds.Properties[1].Groups[2].OptionIDs, id)
		_, err := ResolveConfig(ds, Selectors{StatusSync: "two-way"}, "")
		require.Error(ht, err)
	})
}
