package feddb

import (
	"encoding/json/jsontext"
	"fmt"
	"maps"
	"slices"

	"go.kenn.io/kata/internal/db"
)

// FoldEventsFromDBEvents converts stored db.Event values into db.FoldEvent
// values for BuildScopedLinkPlan.
func FoldEventsFromDBEvents(events []db.Event) []db.FoldEvent {
	if len(events) == 0 {
		return nil
	}
	out := make([]db.FoldEvent, 0, len(events))
	for _, ev := range events {
		out = append(out, FoldEventFromDBEvent(ev))
	}
	return out
}

// FoldEventFromDBEvent converts one stored db.Event into a db.FoldEvent for
// BuildScopedLinkPlan.
func FoldEventFromDBEvent(ev db.Event) db.FoldEvent {
	return db.FoldEvent{
		UID:               ev.UID,
		OriginInstanceUID: ev.OriginInstanceUID,
		ProjectUID:        ev.ProjectUID,
		IssueUID:          db.EventIssueUID(ev.IssueUID),
		RelatedIssueUID:   db.EventIssueUID(ev.RelatedIssueUID),
		Type:              ev.Type,
		Actor:             ev.Actor,
		Payload:           jsontext.Value(ev.Payload),
		HLCPhysicalMS:     ev.HLCPhysicalMS,
		HLCCounter:        ev.HLCCounter,
	}
}

// FoldEventFromRemoteEvent converts one db.RemoteEvent into a db.FoldEvent for
// BuildScopedLinkPlan.
func FoldEventFromRemoteEvent(ev db.RemoteEvent) db.FoldEvent {
	return db.FoldEvent{
		UID:               ev.EventUID,
		OriginInstanceUID: ev.OriginInstanceUID,
		ProjectUID:        ev.ProjectUID,
		IssueUID:          db.EventIssueUID(ev.IssueUID),
		RelatedIssueUID:   db.EventIssueUID(ev.RelatedIssueUID),
		Type:              ev.Type,
		Actor:             ev.Actor,
		Payload:           ev.Payload,
		HLCPhysicalMS:     ev.HLCPhysicalMS,
		HLCCounter:        ev.HLCCounter,
	}
}

// ScopedLinkPlan describes the narrow set of links a scoped federation batch
// must reconcile so apply cost stays proportional to the batch rather than the
// binding group.
//
//   - FullScope holds issues whose existence, project membership, or baseline
//     changed (created, snapshotted, moved, soft-deleted, restored, pruned, or
//     affected by a deleted superseded snapshot). Every link touching a UID in
//     FullScope is reconciled, and any child with a parent edge targeting a UID
//     in FullScope is promoted to ParentChildren.
//   - ParentChildren holds children whose parent edges must be reconciled. A
//     parent assignment C -> P puts only C here so P's unrelated children are
//     never loaded or folded.
//   - ExactEdges holds canonical non-parent edges (blocks/related) modified by
//     explicit link events when neither endpoint is in FullScope.
//   - EdgeQueryUIDs holds one lookup endpoint per edge in ExactEdges (preferring
//     the link event's own subject when it is an endpoint in issueScope, then
//     an endpoint in issueScope, so linking to a popular issue never scans its
//     link history).
type ScopedLinkPlan struct {
	FullScope      map[string]struct{}
	ParentChildren map[string]struct{}
	ExactEdges     map[db.FoldLinkKey]struct{}
	EdgeQueryUIDs  map[string]struct{}
}

// BuildScopedLinkPlan constructs a ScopedLinkPlan for one scoped batch.
// When knownBatch is false, every UID in issueScope is placed in FullScope.
func BuildScopedLinkPlan(
	issueScope []string,
	extraLinkScope []string,
	batchEvents []db.FoldEvent,
	knownBatch bool,
) *ScopedLinkPlan {
	p := &ScopedLinkPlan{
		FullScope:      map[string]struct{}{},
		ParentChildren: map[string]struct{}{},
		ExactEdges:     map[db.FoldLinkKey]struct{}{},
		EdgeQueryUIDs:  map[string]struct{}{},
	}
	for _, uid := range extraLinkScope {
		if uid != "" {
			p.FullScope[uid] = struct{}{}
		}
	}
	if !knownBatch {
		for _, uid := range issueScope {
			if uid != "" {
				p.FullScope[uid] = struct{}{}
			}
		}
		return p
	}
	scopeSet := make(map[string]struct{}, len(issueScope))
	for _, uid := range issueScope {
		if uid != "" {
			scopeSet[uid] = struct{}{}
		}
	}
	for _, ev := range batchEvents {
		if !FederationEventAffectsLinks(ev.Type) {
			continue
		}
		switch ev.Type {
		case "issue.created", "issue.snapshot", "issue.moved", "issue.soft_deleted", "issue.restored":
			if ev.IssueUID != "" {
				p.FullScope[ev.IssueUID] = struct{}{}
			}
			for _, edge := range db.EventLinkEdges(ev.Type, ev.IssueUID, ev.Payload) {
				if edge.Type == "parent" && edge.FromUID != "" {
					p.ParentChildren[edge.FromUID] = struct{}{}
				}
			}
		case "issue.linked", "issue.unlinked", "issue.links_changed":
			for _, edge := range db.EventLinkEdges(ev.Type, ev.IssueUID, ev.Payload) {
				if edge.Type == "parent" {
					if edge.FromUID != "" {
						p.ParentChildren[edge.FromUID] = struct{}{}
					}
					continue
				}
				p.ExactEdges[edge] = struct{}{}
				if _, ok := scopeSet[ev.IssueUID]; ok && (ev.IssueUID == edge.FromUID || ev.IssueUID == edge.ToUID) {
					p.EdgeQueryUIDs[ev.IssueUID] = struct{}{}
				} else if _, ok := scopeSet[edge.FromUID]; ok {
					p.EdgeQueryUIDs[edge.FromUID] = struct{}{}
				} else if _, ok := scopeSet[edge.ToUID]; ok {
					p.EdgeQueryUIDs[edge.ToUID] = struct{}{}
				} else if edge.FromUID != "" {
					p.EdgeQueryUIDs[edge.FromUID] = struct{}{}
				}
			}
		default:
			if ev.IssueUID != "" {
				p.FullScope[ev.IssueUID] = struct{}{}
			}
		}
	}
	return p
}

// Empty reports whether the plan has no scoped link work to reconcile.
func (p *ScopedLinkPlan) Empty() bool {
	return len(p.FullScope) == 0 && len(p.ParentChildren) == 0 && len(p.ExactEdges) == 0
}

// Round1QueryUIDs returns the sorted distinct UIDs to look up in the link
// reference index during round 1.
func (p *ScopedLinkPlan) Round1QueryUIDs() []string {
	seen := make(map[string]struct{}, len(p.FullScope)+len(p.ParentChildren)+len(p.EdgeQueryUIDs))
	for uid := range p.FullScope {
		seen[uid] = struct{}{}
	}
	for uid := range p.ParentChildren {
		seen[uid] = struct{}{}
	}
	for uid := range p.EdgeQueryUIDs {
		seen[uid] = struct{}{}
	}
	return sortedUIDKeys(seen)
}

// ExpandParentChildren inspects round-1 link events for any child whose parent
// is in FullScope and adds newly discovered children to ParentChildren so round
// 2 can load their complete parent history for clearOlderParents tombstones.
func (p *ScopedLinkPlan) ExpandParentChildren(events []db.FoldEvent) []string {
	if len(p.FullScope) == 0 {
		return nil
	}
	added := map[string]struct{}{}
	for _, ev := range events {
		for _, edge := range db.EventLinkEdges(ev.Type, ev.IssueUID, ev.Payload) {
			if edge.Type != "parent" || edge.FromUID == "" {
				continue
			}
			if _, targetInFull := p.FullScope[edge.ToUID]; !targetInFull {
				continue
			}
			if _, inFull := p.FullScope[edge.FromUID]; inFull {
				continue
			}
			if _, inParents := p.ParentChildren[edge.FromUID]; inParents {
				continue
			}
			p.ParentChildren[edge.FromUID] = struct{}{}
			added[edge.FromUID] = struct{}{}
		}
	}
	return sortedUIDKeys(added)
}

// CoversEdge reports whether key belongs to this plan's reconciled link set.
func (p *ScopedLinkPlan) CoversEdge(key db.FoldLinkKey) bool {
	key = db.CanonicalFoldLinkKey(key.FromUID, key.ToUID, key.Type)
	if _, ok := p.FullScope[key.FromUID]; ok {
		return true
	}
	if _, ok := p.FullScope[key.ToUID]; ok {
		return true
	}
	if key.Type == "parent" {
		if _, ok := p.ParentChildren[key.FromUID]; ok {
			return true
		}
	}
	_, ok := p.ExactEdges[key]
	return ok
}

// CoversParentOf reports whether this plan owns reconciling childUID's outgoing
// parent link.
func (p *ScopedLinkPlan) CoversParentOf(childUID string) bool {
	if _, ok := p.FullScope[childUID]; ok {
		return true
	}
	_, ok := p.ParentChildren[childUID]
	return ok
}

// ParentScopeUIDs returns the sorted union of FullScope and ParentChildren.
func (p *ScopedLinkPlan) ParentScopeUIDs() []string {
	seen := make(map[string]struct{}, len(p.FullScope)+len(p.ParentChildren))
	for uid := range p.FullScope {
		seen[uid] = struct{}{}
	}
	for uid := range p.ParentChildren {
		seen[uid] = struct{}{}
	}
	return sortedUIDKeys(seen)
}

// FullScopeUIDs returns the sorted UIDs in FullScope.
func (p *ScopedLinkPlan) FullScopeUIDs() []string {
	return sortedUIDKeys(p.FullScope)
}

// EdgeQueryUIDList returns the sorted UIDs in EdgeQueryUIDs not already in FullScope.
func (p *ScopedLinkPlan) EdgeQueryUIDList() []string {
	seen := make(map[string]struct{}, len(p.EdgeQueryUIDs))
	for uid := range p.EdgeQueryUIDs {
		if _, inFull := p.FullScope[uid]; !inFull {
			seen[uid] = struct{}{}
		}
	}
	return sortedUIDKeys(seen)
}

func sortedUIDKeys(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for uid := range m {
		out = append(out, uid)
	}
	slices.Sort(out)
	return out
}

// ScopedParentGraphInput carries the pre-loaded parent adjacency information
// and on-demand loaders for ValidateScopedFederatedParentGraph.
//
// KnownParents maps each child UID whose persisted outgoing parent in the
// binding group is already known to its parent UID (or "" when none exists).
// KnownChildren maps each parent UID whose complete persisted incoming parent
// child list in the binding group is already known to its child UIDs (nil/empty
// when none exist).
type ScopedParentGraphInput struct {
	Plan          *ScopedLinkPlan
	Desired       []db.FoldLinkKey
	Existing      []db.FoldLinkKey
	KnownParents  map[string]string
	KnownChildren map[string][]string
	FetchParents  func(uids []string) (map[string]string, error)
	FetchChildren func(uids []string) (map[string][]string, error)
	MaxDepth      int // defaults to db.MaxParentDepth when <= 0
}

// ValidateScopedFederatedParentGraph enforces the exact same single-parent,
// acyclicity, and maximum parent-chain depth invariants as full-group
// validateFederatedParentGraph, using only the scoped batch delta plus
// on-demand lookups along newly connected parent chains.
func ValidateScopedFederatedParentGraph(in ScopedParentGraphInput) error {
	maxDepth := in.MaxDepth
	if maxDepth <= 0 {
		maxDepth = db.MaxParentDepth
	}
	desiredParents := map[string]string{}
	for _, key := range in.Desired {
		if key.Type != "parent" {
			continue
		}
		if existing, ok := desiredParents[key.FromUID]; ok && existing != key.ToUID {
			return fmt.Errorf("%w: issue %s has multiple parents", db.ErrFederationIngestValidation, key.FromUID)
		}
		desiredParents[key.FromUID] = key.ToUID
	}
	existingParents := map[string]string{}
	for _, key := range in.Existing {
		if key.Type != "parent" {
			continue
		}
		existingParents[key.FromUID] = key.ToUID
	}

	// Build the final parent override map for every child owned by this plan.
	// Any child in FullScope ∪ ParentChildren without a desired parent has its
	// parent explicitly cleared (""), overriding any persisted row.
	finalParentOverride := make(map[string]string, len(in.Plan.FullScope)+len(in.Plan.ParentChildren)+len(desiredParents))
	for uid := range in.Plan.FullScope {
		finalParentOverride[uid] = ""
	}
	for uid := range in.Plan.ParentChildren {
		finalParentOverride[uid] = ""
	}
	maps.Copy(finalParentOverride, desiredParents)

	// Identify newly added or reparented parent edges. Deletions and unchanged
	// edges cannot introduce a cycle or increase any chain's depth.
	var changedChildren []string
	addedChildrenByParent := map[string][]string{}
	for child, parent := range desiredParents {
		if existingParents[child] != parent {
			changedChildren = append(changedChildren, child)
		}
		addedChildrenByParent[parent] = append(addedChildrenByParent[parent], child)
	}
	if len(changedChildren) == 0 {
		return nil
	}
	slices.Sort(changedChildren)

	knownParents := in.KnownParents
	if knownParents == nil {
		knownParents = map[string]string{}
	}
	knownChildren := in.KnownChildren
	if knownChildren == nil {
		knownChildren = map[string][]string{}
	}

	fetchParentsBatch := func(uids []string) error {
		if len(uids) == 0 {
			return nil
		}
		var unknown []string
		seenUnknown := map[string]struct{}{}
		for _, uid := range uids {
			if _, overridden := finalParentOverride[uid]; overridden {
				continue
			}
			if _, ok := knownParents[uid]; ok {
				continue
			}
			if _, dup := seenUnknown[uid]; dup {
				continue
			}
			seenUnknown[uid] = struct{}{}
			unknown = append(unknown, uid)
		}
		if len(unknown) == 0 {
			return nil
		}
		var fetched map[string]string
		if in.FetchParents != nil {
			var err error
			fetched, err = in.FetchParents(unknown)
			if err != nil {
				return err
			}
		}
		for _, uid := range unknown {
			knownParents[uid] = fetched[uid]
		}
		return nil
	}

	parentOfKnown := func(uid string) string {
		if parent, overridden := finalParentOverride[uid]; overridden {
			return parent
		}
		return knownParents[uid]
	}

	childrenOfBatch := func(uids []string) (map[string][]string, error) {
		var unknown []string
		for _, uid := range uids {
			if _, ok := knownChildren[uid]; !ok {
				unknown = append(unknown, uid)
			}
		}
		if len(unknown) > 0 {
			var fetched map[string][]string
			if in.FetchChildren != nil {
				var err error
				fetched, err = in.FetchChildren(unknown)
				if err != nil {
					return nil, err
				}
			}
			for _, uid := range unknown {
				knownChildren[uid] = fetched[uid]
			}
		}
		out := make(map[string][]string, len(uids))
		for _, parentUID := range uids {
			seen := map[string]struct{}{}
			var children []string
			for _, c := range knownChildren[parentUID] {
				if override, overridden := finalParentOverride[c]; overridden && override != parentUID {
					continue
				}
				if _, ok := seen[c]; !ok {
					seen[c] = struct{}{}
					children = append(children, c)
				}
			}
			for _, c := range addedChildrenByParent[parentUID] {
				if _, ok := seen[c]; !ok {
					seen[c] = struct{}{}
					children = append(children, c)
				}
			}
			out[parentUID] = children
		}
		return out, nil
	}

	// Validate all newly added or reparented children in lockstep depth waves
	// so unknown ancestors at each depth are fetched in one batched query:
	// 1) Walk ancestors upward to detect cycles and measure edgesUp per child.
	// 2) BFS descendants downward to ensure max(descendantDepth) + edgesUp < maxDepth.
	type upwardWalker struct {
		child   string
		current string
		seen    map[string]struct{}
		edgesUp int
		done    bool
	}
	walkers := make([]upwardWalker, len(changedChildren))
	for i, child := range changedChildren {
		walkers[i] = upwardWalker{
			child:   child,
			current: child,
			seen:    map[string]struct{}{},
		}
	}
	edgesUpByChild := make(map[string]int, len(changedChildren))
	for depth := range maxDepth {
		var toFetch []string
		for i := range walkers {
			if walkers[i].done {
				continue
			}
			if _, ok := walkers[i].seen[walkers[i].current]; ok {
				return fmt.Errorf("%w: %w", db.ErrFederationIngestValidation, db.ErrParentCycle)
			}
			walkers[i].seen[walkers[i].current] = struct{}{}
			toFetch = append(toFetch, walkers[i].current)
		}
		if len(toFetch) == 0 {
			break
		}
		if err := fetchParentsBatch(toFetch); err != nil {
			return err
		}
		for i := range walkers {
			if walkers[i].done {
				continue
			}
			parentUID := parentOfKnown(walkers[i].current)
			if parentUID == "" {
				walkers[i].done = true
				edgesUpByChild[walkers[i].child] = walkers[i].edgesUp
				continue
			}
			walkers[i].current = parentUID
			walkers[i].edgesUp++
			if _, ok := walkers[i].seen[walkers[i].current]; ok {
				return fmt.Errorf("%w: %w", db.ErrFederationIngestValidation, db.ErrParentCycle)
			}
			if depth == maxDepth-1 {
				return fmt.Errorf("%w: parent chain exceeds depth limit %d",
					db.ErrFederationIngestValidation, maxDepth)
			}
		}
	}

	// Descendant BFS: check whether any chain through any changed child reaches
	// maxDepth edges, batched across all changed children at each downward hop.
	maxEdgesUp := make(map[string]int, len(changedChildren))
	frontier := make([]string, 0, len(changedChildren))
	for _, child := range changedChildren {
		maxEdgesUp[child] = edgesUpByChild[child]
		frontier = append(frontier, child)
	}
	for len(frontier) > 0 {
		byParent, err := childrenOfBatch(frontier)
		if err != nil {
			return err
		}
		var next []string
		inNext := map[string]struct{}{}
		for _, node := range frontier {
			parentEdges := maxEdgesUp[node]
			for _, c := range byParent[node] {
				nextEdges := parentEdges + 1
				if nextEdges >= maxDepth {
					return fmt.Errorf("%w: parent chain exceeds depth limit %d",
						db.ErrFederationIngestValidation, maxDepth)
				}
				if prev, ok := maxEdgesUp[c]; !ok || nextEdges > prev {
					maxEdgesUp[c] = nextEdges
					if _, queued := inNext[c]; !queued {
						inNext[c] = struct{}{}
						next = append(next, c)
					}
				}
			}
		}
		frontier = next
	}
	return nil
}
