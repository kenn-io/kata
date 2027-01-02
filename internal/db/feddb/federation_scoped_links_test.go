package feddb

import (
	"encoding/json/jsontext"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestBuildScopedLinkPlanPopularParentAndDeletedSnapshot(t *testing.T) {
	t.Parallel()
	const (
		child   = "01CCCCCCCCCCCCCCCCCCCCCCCC"
		parent  = "01PPPPPPPPPPPPPPPPPPPPPPPP"
		sibling = "01SSSSSSSSSSSSSSSSSSSSSSSS"
		other   = "01OOOOOOOOOOOOOOOOOOOOOOOO"
	)

	t.Run("explicit parent link never widens popular parent into FullScope", func(t *testing.T) {
		ev := db.FoldEvent{
			IssueUID: child,
			Type:     "issue.linked",
			Payload:  jsontext.Value(`{"from_uid":"` + child + `","to_uid":"` + parent + `","type":"parent"}`),
		}
		plan := BuildScopedLinkPlan([]string{child}, nil, []db.FoldEvent{ev}, true)
		require.Empty(t, plan.FullScope)
		require.Contains(t, plan.ParentChildren, child)
		require.NotContains(t, plan.ParentChildren, parent)
		require.Equal(t, []string{child}, plan.Round1QueryUIDs())
		require.True(t, plan.CoversEdge(db.FoldLinkKey{FromUID: child, ToUID: parent, Type: "parent"}))
		require.False(t, plan.CoversEdge(db.FoldLinkKey{FromUID: sibling, ToUID: parent, Type: "parent"}))
		require.Nil(t, plan.ExpandParentChildren([]db.FoldEvent{
			{IssueUID: sibling, Type: "issue.linked", Payload: jsontext.Value(`{"from_uid":"` + sibling + `","to_uid":"` + parent + `","type":"parent"}`)},
		}))
	})

	t.Run("explicit blocks link picks issueScope endpoint as query key", func(t *testing.T) {
		ev := db.FoldEvent{
			IssueUID: child,
			Type:     "issue.links_changed",
			Payload:  jsontext.Value(`{"blocked_by_added_uids":["` + parent + `"]}`),
		}
		plan := BuildScopedLinkPlan([]string{child}, nil, []db.FoldEvent{ev}, true)
		require.Empty(t, plan.FullScope)
		require.Equal(t, []string{child}, plan.Round1QueryUIDs())
		require.True(t, plan.CoversEdge(db.FoldLinkKey{FromUID: parent, ToUID: child, Type: "blocks"}))
		require.False(t, plan.CoversEdge(db.FoldLinkKey{FromUID: parent, ToUID: other, Type: "blocks"}))
	})

	t.Run("both endpoints in scope prefers link event subject across link event types", func(t *testing.T) {
		const (
			blocker = "01AAAAAAAAAAAAAAAAAAAAAAAA"
			task    = "01ZZZZZZZZZZZZZZZZZZZZZZZZ"
		)
		cases := []struct {
			name string
			ev   db.FoldEvent
			edge db.FoldLinkKey
		}{
			{
				name: "links_changed blocked_by",
				ev: db.FoldEvent{
					IssueUID: task,
					Type:     "issue.links_changed",
					Payload:  jsontext.Value(`{"blocked_by_added_uids":["` + blocker + `"]}`),
				},
				edge: db.FoldLinkKey{FromUID: blocker, ToUID: task, Type: "blocks"},
			},
			{
				name: "links_changed related with smaller peer",
				ev: db.FoldEvent{
					IssueUID: task,
					Type:     "issue.links_changed",
					Payload:  jsontext.Value(`{"related_added_uids":["` + blocker + `"]}`),
				},
				edge: db.FoldLinkKey{FromUID: blocker, ToUID: task, Type: "related"},
			},
			{
				name: "issue.linked with to_uid as subject",
				ev: db.FoldEvent{
					IssueUID: task,
					Type:     "issue.linked",
					Payload:  jsontext.Value(`{"from_uid":"` + blocker + `","to_uid":"` + task + `","type":"blocks"}`),
				},
				edge: db.FoldLinkKey{FromUID: blocker, ToUID: task, Type: "blocks"},
			},
			{
				name: "issue.unlinked with to_uid as subject",
				ev: db.FoldEvent{
					IssueUID: task,
					Type:     "issue.unlinked",
					Payload:  jsontext.Value(`{"from_uid":"` + blocker + `","to_uid":"` + task + `","link_from_uid":"` + blocker + `","link_to_uid":"` + task + `","type":"blocks"}`),
				},
				edge: db.FoldLinkKey{FromUID: blocker, ToUID: task, Type: "blocks"},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				plan := BuildScopedLinkPlan([]string{blocker, task}, nil, []db.FoldEvent{tc.ev}, true)
				require.Empty(t, plan.FullScope)
				require.Equal(t, []string{task}, plan.Round1QueryUIDs())
				require.True(t, plan.CoversEdge(tc.edge))
			})
		}

		// When ev.IssueUID is not in scopeSet or is not an edge endpoint, fall back to FromUID -> ToUID -> FromUID.
		notInScope := BuildScopedLinkPlan([]string{blocker}, nil, []db.FoldEvent{{
			IssueUID: task,
			Type:     "issue.linked",
			Payload:  jsontext.Value(`{"from_uid":"` + blocker + `","to_uid":"` + task + `","type":"blocks"}`),
		}}, true)
		require.Equal(t, []string{blocker}, notInScope.Round1QueryUIDs())

		unrelatedSubject := BuildScopedLinkPlan([]string{blocker, task, other}, nil, []db.FoldEvent{{
			IssueUID: other,
			Type:     "issue.linked",
			Payload:  jsontext.Value(`{"from_uid":"` + blocker + `","to_uid":"` + task + `","type":"blocks"}`),
		}}, true)
		require.Equal(t, []string{blocker}, unrelatedSubject.Round1QueryUIDs())
	})

	t.Run("deferred parent arrival expands discovered child into ParentChildren", func(t *testing.T) {
		ev := db.FoldEvent{
			IssueUID: parent,
			Type:     "issue.created",
			Payload:  jsontext.Value(`{"uid":"` + parent + `","links":[]}`),
		}
		plan := BuildScopedLinkPlan([]string{parent}, nil, []db.FoldEvent{ev}, true)
		require.Contains(t, plan.FullScope, parent)
		discovered := []db.FoldEvent{{
			IssueUID: child,
			Type:     "issue.linked",
			Payload:  jsontext.Value(`{"from_uid":"` + child + `","to_uid":"` + parent + `","type":"parent"}`),
		}}
		extra := plan.ExpandParentChildren(discovered)
		require.Equal(t, []string{child}, extra)
		require.True(t, plan.CoversEdge(db.FoldLinkKey{FromUID: child, ToUID: other, Type: "parent"}))
		require.False(t, plan.CoversEdge(db.FoldLinkKey{FromUID: child, ToUID: other, Type: "blocks"}))
	})
}

func TestValidateScopedFederatedParentGraph(t *testing.T) {
	t.Parallel()
	const (
		a = "01AAAAAAAAAAAAAAAAAAAAAAAA"
		b = "01BBBBBBBBBBBBBBBBBBBBBBBB"
		c = "01CCCCCCCCCCCCCCCCCCCCCCCC"
		d = "01DDDDDDDDDDDDDDDDDDDDDDDD"
		e = "01EEEEEEEEEEEEEEEEEEEEEEEE"
	)

	t.Run("leaf to root uses zero extra fetches", func(t *testing.T) {
		plan := BuildScopedLinkPlan([]string{a}, nil, []db.FoldEvent{{
			IssueUID: a, Type: "issue.linked",
			Payload: jsontext.Value(`{"from_uid":"` + a + `","to_uid":"` + b + `","type":"parent"}`),
		}}, true)
		fetchCalls := 0
		err := ValidateScopedFederatedParentGraph(ScopedParentGraphInput{
			Plan:          plan,
			Desired:       []db.FoldLinkKey{{FromUID: a, ToUID: b, Type: "parent"}},
			KnownParents:  map[string]string{a: "", b: ""},
			KnownChildren: map[string][]string{a: nil},
			FetchParents: func([]string) (map[string]string, error) {
				fetchCalls++
				return nil, nil
			},
			FetchChildren: func([]string) (map[string][]string, error) {
				fetchCalls++
				return nil, nil
			},
			MaxDepth: 4,
		})
		require.NoError(t, err)
		require.Zero(t, fetchCalls)
	})

	t.Run("rejects cycle via persisted ancestors", func(t *testing.T) {
		plan := BuildScopedLinkPlan([]string{c}, nil, []db.FoldEvent{{
			IssueUID: c, Type: "issue.linked",
			Payload: jsontext.Value(`{"from_uid":"` + c + `","to_uid":"` + a + `","type":"parent"}`),
		}}, true)
		// Persisted: a -> b -> c; batch adds c -> a.
		persistedParent := map[string]string{a: b, b: c}
		err := ValidateScopedFederatedParentGraph(ScopedParentGraphInput{
			Plan:         plan,
			Desired:      []db.FoldLinkKey{{FromUID: c, ToUID: a, Type: "parent"}},
			KnownParents: map[string]string{a: b},
			FetchParents: func(uids []string) (map[string]string, error) {
				out := map[string]string{}
				for _, u := range uids {
					out[u] = persistedParent[u]
				}
				return out, nil
			},
			MaxDepth: 3,
		})
		require.ErrorIs(t, err, db.ErrParentCycle)
	})

	t.Run("rejects depth exceeded by existing descendants below reparented node", func(t *testing.T) {
		// Persisted: e -> d -> c, and b -> a. Batch attaches c -> b, making e->d->c->b->a (4 edges == MaxDepth).
		plan := BuildScopedLinkPlan([]string{c}, nil, []db.FoldEvent{{
			IssueUID: c, Type: "issue.linked",
			Payload: jsontext.Value(`{"from_uid":"` + c + `","to_uid":"` + b + `","type":"parent"}`),
		}}, true)
		persistedParent := map[string]string{b: a, d: c, e: d}
		persistedChildren := map[string][]string{a: {b}, c: {d}, d: {e}}
		err := ValidateScopedFederatedParentGraph(ScopedParentGraphInput{
			Plan:          plan,
			Desired:       []db.FoldLinkKey{{FromUID: c, ToUID: b, Type: "parent"}},
			KnownParents:  map[string]string{b: a},
			KnownChildren: map[string][]string{c: {d}},
			FetchParents: func(uids []string) (map[string]string, error) {
				out := map[string]string{}
				for _, u := range uids {
					out[u] = persistedParent[u]
				}
				return out, nil
			},
			FetchChildren: func(uids []string) (map[string][]string, error) {
				out := map[string][]string{}
				for _, u := range uids {
					out[u] = persistedChildren[u]
				}
				return out, nil
			},
			MaxDepth: 4,
		})
		require.ErrorIs(t, err, db.ErrFederationIngestValidation)
		require.ErrorContains(t, err, "depth limit 4")
	})

	t.Run("allows reparent when same batch detaches deep descendant", func(t *testing.T) {
		// Persisted: e -> d -> c, b -> a. Batch attaches c -> b AND unlinks e -> d, leaving d->c->b->a (3 edges < 4).
		plan := BuildScopedLinkPlan([]string{c, e}, nil, []db.FoldEvent{
			{IssueUID: c, Type: "issue.linked", Payload: jsontext.Value(`{"from_uid":"` + c + `","to_uid":"` + b + `","type":"parent"}`)},
			{IssueUID: e, Type: "issue.unlinked", Payload: jsontext.Value(`{"from_uid":"` + e + `","to_uid":"` + d + `","link_from_uid":"` + e + `","link_to_uid":"` + d + `","type":"parent"}`)},
		}, true)
		persistedParent := map[string]string{b: a, d: c, e: d}
		persistedChildren := map[string][]string{a: {b}, c: {d}, d: {e}}
		err := ValidateScopedFederatedParentGraph(ScopedParentGraphInput{
			Plan:          plan,
			Desired:       []db.FoldLinkKey{{FromUID: c, ToUID: b, Type: "parent"}},
			Existing:      []db.FoldLinkKey{{FromUID: e, ToUID: d, Type: "parent"}},
			KnownParents:  map[string]string{b: a},
			KnownChildren: map[string][]string{c: {d}},
			FetchParents: func(uids []string) (map[string]string, error) {
				out := map[string]string{}
				for _, u := range uids {
					out[u] = persistedParent[u]
				}
				return out, nil
			},
			FetchChildren: func(uids []string) (map[string][]string, error) {
				out := map[string][]string{}
				for _, u := range uids {
					out[u] = persistedChildren[u]
				}
				return out, nil
			},
			MaxDepth: 4,
		})
		require.NoError(t, err)
	})

	t.Run("batches unknown ancestors by depth level across changed children", func(t *testing.T) {
		// 10 children attached to 10 distinct parents with 10 distinct grandparents:
		// lockstep depth waves must issue at most 2 FetchParents calls (not 20).
		const n = 10
		persistedParent := map[string]string{}
		var issueScope []string
		var batch []db.FoldEvent
		var desired []db.FoldLinkKey
		for i := range n {
			child := fmt.Sprintf("01C%023d", i)
			parent := fmt.Sprintf("01P%023d", i)
			grand := fmt.Sprintf("01G%023d", i)
			persistedParent[parent] = grand
			issueScope = append(issueScope, child)
			batch = append(batch, db.FoldEvent{
				IssueUID: child,
				Type:     "issue.linked",
				Payload:  jsontext.Value(fmt.Sprintf(`{"from_uid":%q,"to_uid":%q,"type":"parent"}`, child, parent)),
			})
			desired = append(desired, db.FoldLinkKey{FromUID: child, ToUID: parent, Type: "parent"})
		}
		plan := BuildScopedLinkPlan(issueScope, nil, batch, true)
		var fetchCalls int
		err := ValidateScopedFederatedParentGraph(ScopedParentGraphInput{
			Plan:         plan,
			Desired:      desired,
			KnownParents: map[string]string{},
			FetchParents: func(uids []string) (map[string]string, error) {
				fetchCalls++
				out := make(map[string]string, len(uids))
				for _, u := range uids {
					out[u] = persistedParent[u]
				}
				return out, nil
			},
			MaxDepth: 16,
		})
		require.NoError(t, err)
		require.Equal(t, 2, fetchCalls, "expected one FetchParents call per ancestor depth wave")
	})
}
