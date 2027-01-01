package dbtest

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/shortid"
)

const crockfordBase32 = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

func seededULID(rng *rand.Rand) string {
	var b [26]byte
	b[0] = '0'
	b[1] = '1'
	for i := 2; i < 26; i++ {
		b[i] = crockfordBase32[rng.IntN(len(crockfordBase32))]
	}
	return string(b[:])
}

func sortFoldLinkKeys(edges []db.FoldLinkKey) []db.FoldLinkKey {
	out := slices.Clone(edges)
	slices.SortFunc(out, func(a, b db.FoldLinkKey) int {
		if c := cmp.Compare(a.FromUID, b.FromUID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.ToUID, b.ToUID); c != 0 {
			return c
		}
		return cmp.Compare(a.Type, b.Type)
	})
	return slices.Compact(out)
}

func endpointsFromEdges(edges []db.FoldLinkKey) []string {
	if len(edges) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(edges)*2)
	out := make([]string, 0, len(edges)*2)
	for _, e := range edges {
		for _, uid := range []string{e.FromUID, e.ToUID} {
			if uid == "" {
				continue
			}
			if _, ok := seen[uid]; !ok {
				seen[uid] = struct{}{}
				out = append(out, uid)
			}
		}
	}
	slices.Sort(out)
	return out
}

// LinkEndpointParserFixture holds one randomized event and its generator-owned
// ground-truth edges/endpoints so Go's EventLinkEdges/EventLinkEndpointUIDs,
// SQLite's event_link_refs triggers/backfill, and PostgreSQL's
// kata_event_link_uids/production lookup query are all verified independently.
type LinkEndpointParserFixture struct {
	EventUID          string
	IssueUID          string
	Type              string
	Payload           jsontext.Value
	ExpectedEdges     []db.FoldLinkKey
	ExpectedEndpoints []string
	Linkless          bool
}

// RunLinkEndpointParserParity generates 150 deterministic randomized events
// spanning all link-bearing event types, linkless variants, non-link events,
// and malformed JSON, verifying both Go's EventLinkEdges/EventLinkEndpointUIDs
// AND the backend's indexed endpoint UIDs against independent generator ground
// truth.
func RunLinkEndpointParserParity(
	t *testing.T,
	queryIndexed func(ctx context.Context, fixture LinkEndpointParserFixture) ([]string, error),
) {
	t.Helper()
	ctx := t.Context()
	//nolint:gosec // Deterministic seeded PRNG for reproducible test generation.
	rng := rand.New(rand.NewPCG(0x5c09ed11, 0x20270101))

	pool := make([]string, 12)
	for i := range pool {
		pool[i] = seededULID(rng)
	}
	pick := func() string { return pool[rng.IntN(len(pool))] }
	pickOther := func(exclude string) string {
		for {
			if cand := pick(); cand != exclude {
				return cand
			}
		}
	}
	pickSlice := func(maxLen int) []string {
		n := 1 + rng.IntN(maxLen)
		out := make([]string, 0, n)
		for range n {
			out = append(out, pickOther(""))
		}
		return out
	}
	linkTypes := []string{"parent", "blocks", "related"}

	for i := range 150 {
		issueUID := pick()
		evUID := seededULID(rng)
		var typ string
		var payload map[string]any
		var wantEdges []db.FoldLinkKey
		linkless := false

		switch i % 10 {
		case 0: // issue.linked (normal or reversed issue_uid)
			typ = "issue.linked"
			from := issueUID
			to := pickOther(from)
			if rng.IntN(2) == 0 {
				from, to = to, from
			}
			lt := linkTypes[rng.IntN(len(linkTypes))]
			payload = map[string]any{
				"issue_uid": issueUID,
				"from_uid":  from,
				"to_uid":    to,
				"type":      lt,
			}
			wantEdges = []db.FoldLinkKey{db.CanonicalFoldLinkKey(from, to, lt)}
		case 1: // issue.unlinked (standard or link_from_uid/link_to_uid override)
			typ = "issue.unlinked"
			from := issueUID
			to := pickOther(from)
			lt := linkTypes[rng.IntN(len(linkTypes))]
			payload = map[string]any{
				"issue_uid": issueUID,
				"from_uid":  from,
				"to_uid":    to,
				"type":      lt,
			}
			edgeFrom, edgeTo := from, to
			if rng.IntN(2) == 0 {
				edgeFrom = pick()
				edgeTo = pickOther(edgeFrom)
				payload["link_from_uid"] = edgeFrom
				payload["link_to_uid"] = edgeTo
			}
			wantEdges = []db.FoldLinkKey{db.CanonicalFoldLinkKey(edgeFrom, edgeTo, lt)}
		case 2, 3: // issue.links_changed exercising all 8 add/remove fields independently
			typ = "issue.links_changed"
			payload = map[string]any{"issue_uid": issueUID}
			if rng.IntN(2) == 0 {
				p := pickOther(issueUID)
				payload["parent_set_uid"] = p
				wantEdges = append(wantEdges, db.CanonicalFoldLinkKey(issueUID, p, "parent"))
			}
			if rng.IntN(2) == 0 {
				p := pickOther(issueUID)
				payload["parent_removed_uid"] = p
				wantEdges = append(wantEdges, db.CanonicalFoldLinkKey(issueUID, p, "parent"))
			}
			deltaFields := []struct {
				name     string
				linkType string
				incoming bool
			}{
				{"blocks_added_uids", "blocks", false},
				{"blocks_removed_uids", "blocks", false},
				{"blocked_by_added_uids", "blocks", true},
				{"blocked_by_removed_uids", "blocks", true},
				{"related_added_uids", "related", false},
				{"related_removed_uids", "related", false},
			}
			for _, f := range deltaFields {
				if rng.IntN(2) == 0 {
					vals := pickSlice(2)
					payload[f.name] = vals
					for _, u := range vals {
						from, to := issueUID, u
						if f.incoming {
							from, to = u, issueUID
						}
						wantEdges = append(wantEdges, db.CanonicalFoldLinkKey(from, to, f.linkType))
					}
				}
			}
		case 4: // issue.created with links
			typ = "issue.created"
			payload, wantEdges = randomDocPayloadWithEdges(rng, issueUID, pool, 1+rng.IntN(3))
		case 5: // issue.snapshot with links
			typ = "issue.snapshot"
			payload, wantEdges = randomDocPayloadWithEdges(rng, issueUID, pool, 1+rng.IntN(3))
		case 6: // issue.moved with snapshot links
			typ = "issue.moved"
			var snap map[string]any
			snap, wantEdges = randomDocPayloadWithEdges(rng, issueUID, pool, 1+rng.IntN(3))
			payload = map[string]any{
				"issue_uid":        issueUID,
				"from_project_uid": "01A00000000000000000000001",
				"to_project_uid":   "01B00000000000000000000002",
				"snapshot":         snap,
			}
		case 7: // linkless created / snapshot / moved
			linkless = true
			switch rng.IntN(3) {
			case 0:
				typ = "issue.created"
				payload, _ = randomDocPayloadWithEdges(rng, issueUID, pool, 0)
			case 1:
				typ = "issue.snapshot"
				payload, _ = randomDocPayloadWithEdges(rng, issueUID, pool, 0)
			default:
				typ = "issue.moved"
				snap, _ := randomDocPayloadWithEdges(rng, issueUID, pool, 0)
				payload = map[string]any{
					"issue_uid":        issueUID,
					"from_project_uid": "01A00000000000000000000001",
					"to_project_uid":   "01B00000000000000000000002",
					"snapshot":         snap,
				}
			}
		case 8: // non-link event types
			linkless = true
			nonLink := []string{"issue.updated", "issue.soft_deleted", "issue.restored"}
			typ = nonLink[rng.IntN(len(nonLink))]
			payload = map[string]any{"issue_uid": issueUID, "title": fmt.Sprintf("t-%d", i)}
		case 9: // malformed / edge-case JSON shapes must never crash triggers or functions
			switch rng.IntN(3) {
			case 0:
				typ = "issue.created"
				linkless = true
				payload = map[string]any{"uid": issueUID, "links": "scalar"}
			case 1:
				typ = "issue.moved"
				linkless = true
				payload = map[string]any{"issue_uid": issueUID, "snapshot": "not-an-object"}
			default:
				// Malformed non-string element in array: Go's stringSlice unmarshal
				// rejects the array (matching FoldEvents), while SQLite triggers and
				// PostgreSQL kata_event_link_uids must handle it without error.
				typ = "issue.links_changed"
				peer := pickOther(issueUID)
				payload = map[string]any{
					"issue_uid":         issueUID,
					"blocks_added_uids": []any{123, "", peer},
				}
			}
		}

		wantEdges = sortFoldLinkKeys(wantEdges)
		wantUIDs := endpointsFromEdges(wantEdges)

		raw, err := json.Marshal(payload)
		require.NoError(t, err)
		fixture := LinkEndpointParserFixture{
			EventUID:          evUID,
			IssueUID:          issueUID,
			Type:              typ,
			Payload:           jsontext.Value(raw),
			ExpectedEdges:     wantEdges,
			ExpectedEndpoints: wantUIDs,
			Linkless:          linkless,
		}

		// 1. Independently verify Go's EventLinkEdges and EventLinkEndpointUIDs against ground truth.
		gotGoEdges := sortFoldLinkKeys(db.EventLinkEdges(typ, issueUID, fixture.Payload))
		require.Equal(t, wantEdges, gotGoEdges, "fixture %d (%s): Go EventLinkEdges mismatch (payload=%s)", i, typ, string(raw))
		gotGoUIDs := db.EventLinkEndpointUIDs(typ, issueUID, fixture.Payload)
		require.Equal(t, wantUIDs, gotGoUIDs, "fixture %d (%s): Go EventLinkEndpointUIDs mismatch (payload=%s)", i, typ, string(raw))

		// 2. Verify backend indexed endpoints against ground truth.
		indexed, err := queryIndexed(ctx, fixture)
		require.NoError(t, err, "fixture %d (%s): %s", i, typ, string(raw))
		slices.Sort(indexed)
		indexed = slices.Compact(indexed)

		if linkless {
			require.Empty(t, indexed, "linkless fixture %d (%s) must have no indexed endpoints: %s", i, typ, string(raw))
			continue
		}
		for _, wantUID := range wantUIDs {
			require.True(t, slices.Contains(indexed, wantUID),
				"fixture %d (%s): backend index %v missed expected endpoint %s (want=%v, payload=%s)",
				i, typ, indexed, wantUID, wantUIDs, string(raw))
		}
	}
}

func randomDocPayloadWithEdges(rng *rand.Rand, issueUID string, pool []string, numLinks int) (map[string]any, []db.FoldLinkKey) {
	linkTypes := []string{"parent", "blocks", "related"}
	links := make([]map[string]any, 0, numLinks)
	var edges []db.FoldLinkKey
	for range numLinks {
		target := pool[rng.IntN(len(pool))]
		for target == issueUID {
			target = pool[rng.IntN(len(pool))]
		}
		lt := linkTypes[rng.IntN(len(linkTypes))]
		incoming := rng.IntN(2) == 0
		entry := map[string]any{
			"type":         lt,
			"to_issue_uid": target,
			"author":       "tester",
		}
		if incoming {
			entry["incoming"] = true
		}
		links = append(links, entry)
		from, to := issueUID, target
		if incoming && lt != "related" {
			from, to = to, from
		}
		edges = append(edges, db.CanonicalFoldLinkKey(from, to, lt))
	}
	return map[string]any{
		"uid":        issueUID,
		"short_id":   strings.ToLower(issueUID[18:]),
		"title":      "doc",
		"body":       "",
		"author":     "tester",
		"status":     "open",
		"metadata":   map[string]any{},
		"created_at": "2026-05-23T12:00:00.000Z",
		"links":      links,
	}, edges
}

// ScopedFederationDiffPair provides two identically initialized federated
// two-project stores (same project UIDs, instance UID, and bindings) so a
// randomized sequence of scoped apply batches can be verified step-by-step
// against full MaterializeFederatedProject rebuilds.
type ScopedFederationDiffPair struct {
	Scoped           db.Storage
	Full             db.Storage
	ProjA            db.Project
	ProjB            db.Project
	FullProjA        db.Project
	FullProjB        db.Project
	DeleteEvent      func(ctx context.Context, store db.Storage, eventUID string) error
	InsertLocalEvent func(ctx context.Context, store db.Storage, project db.Project, ev db.RemoteEvent) error
	SnapshotState    func(ctx context.Context, store db.Storage, projA, projB db.Project) (ScopedDiffState, error)
}

// ScopedDiffIssue captures normalized issue state for differential comparison.
type ScopedDiffIssue struct {
	UID        string
	ProjectUID string
	Title      string
	Status     string
	Deleted    bool
}

// ScopedDiffLink captures normalized link state for differential comparison.
type ScopedDiffLink struct {
	FromUID string
	ToUID   string
	Type    string
	Author  string
}

// ScopedDiffState is the complete comparable state of a two-project binding group.
type ScopedDiffState struct {
	Issues []ScopedDiffIssue
	Links  []ScopedDiffLink
}

// RunScopedFederationDifferential executes deterministic randomized multi-event
// federation batches across both spoke-pull (including cross-project moves,
// snapshots, and superseded-snapshot acknowledgements) and hub-ingest
// topologies, verifying that scoped apply matches full
// MaterializeFederatedProject in both state and error behavior after every
// single batch, including live link removals, parent-cycle rejections, and
// historical project.author_rewritten rewrites.
func RunScopedFederationDifferential(
	t *testing.T,
	newPair func(t *testing.T, role db.FederationRole) ScopedFederationDiffPair,
) {
	t.Helper()
	cases := []struct {
		name string
		role db.FederationRole
		seed uint64
	}{
		{name: "spoke_seed=101", role: db.FederationRoleSpoke, seed: 101},
		{name: "spoke_seed=202", role: db.FederationRoleSpoke, seed: 202},
		{name: "hub_seed=303", role: db.FederationRoleHub, seed: 303},
		{name: "hub_seed=404", role: db.FederationRoleHub, seed: 404},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runScopedFederationDiffSeed(t, newPair, tc.role, tc.seed)
		})
	}
}

func runScopedFederationDiffSeed(
	t *testing.T,
	newPair func(t *testing.T, role db.FederationRole) ScopedFederationDiffPair,
	role db.FederationRole,
	seed uint64,
) {
	t.Helper()
	ctx := t.Context()
	pair := newPair(t, role)
	require.Equal(t, pair.Scoped.InstanceUID(), pair.Full.InstanceUID(), "twin stores must share instance UID")

	//nolint:gosec // Deterministic seeded PRNG for reproducible test generation.
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))

	const poolSize = 10
	issueUIDs := make([]string, poolSize)
	issueShorts := make([]string, poolSize)
	for i := range poolSize {
		u := seededULID(rng)
		s, err := shortid.Derive(u, 6)
		require.NoError(t, err)
		issueUIDs[i] = u
		issueShorts[i] = s
	}

	originA := seededULID(rng)
	originB := seededULID(rng)

	created := map[string]bool{}
	issueProj := map[string]db.Project{}
	var localSnapshots []struct {
		project db.Project
		fullPrj db.Project
		uid     string
	}

	baseClock := int64(9_000_000_000_000)
	seqA := int64(0)
	seqB := int64(0)
	pushAckSeq := int64(0)
	acceptedBatches := 0
	liveRemovalsAttempted := 0
	cycleRejections := 0

	makeEventWithActor := func(proj db.Project, origin, issueUID, typ, actor string, payload map[string]any, hlc int64) db.RemoteEvent {
		raw, err := json.Marshal(payload)
		require.NoError(t, err)
		uid := seededULID(rng)
		createdAt := time.Date(2026, 5, 23, 12, 0, 0, 0, time.UTC)
		ev := db.RemoteEvent{
			EventUID:          uid,
			OriginInstanceUID: origin,
			ProjectUID:        proj.UID,
			ProjectName:       proj.Name,
			Type:              typ,
			Actor:             actor,
			Payload:           jsontext.Value(raw),
			HLCPhysicalMS:     hlc,
			CreatedAt:         createdAt,
		}
		if issueUID != "" {
			ev.IssueUID = &issueUID
		}
		hash, err := db.EventContentHash(db.EventHashInput{
			UID:               ev.EventUID,
			OriginInstanceUID: ev.OriginInstanceUID,
			ProjectUID:        ev.ProjectUID,
			ProjectName:       ev.ProjectName,
			IssueUID:          ev.IssueUID,
			RelatedIssueUID:   ev.RelatedIssueUID,
			Type:              ev.Type,
			Actor:             ev.Actor,
			Payload:           ev.Payload,
			HLCPhysicalMS:     ev.HLCPhysicalMS,
			HLCCounter:        ev.HLCCounter,
			CreatedAt:         createdAt.UTC().Format("2006-01-02T15:04:05.000Z"),
		})
		require.NoError(t, err)
		ev.ContentHash = hash
		return ev
	}
	makeEvent := func(proj db.Project, origin, issueUID, typ string, payload map[string]any, hlc int64) db.RemoteEvent {
		return makeEventWithActor(proj, origin, issueUID, typ, "tester", payload, hlc)
	}

	// Seed 4 initial issues (2 in projA, 2 in projB) plus an initial parent link
	// and a historical project.author_rewritten event so scoped apply exercises
	// author rewriting, live link removals, and parent cycles on every seed.
	for i := range 4 {
		proj, fullProj := pair.ProjA, pair.FullProjA
		if i%2 == 1 {
			proj, fullProj = pair.ProjB, pair.FullProjB
		}
		baseClock += 10
		doc := map[string]any{
			"uid": issueUIDs[i], "short_id": issueShorts[i],
			"title": fmt.Sprintf("init-%d", i), "body": "", "author": "legacy-author",
			"status": "open", "metadata": map[string]any{},
			"created_at": "2026-05-23T12:00:00.000Z", "links": []any{},
		}
		ev := makeEventWithActor(proj, originA, issueUIDs[i], "issue.created", "legacy-author", doc, baseClock)
		_, err := pair.Scoped.InsertRemoteEvent(ctx, proj.ID, ev)
		require.NoError(t, err)
		require.NoError(t, db.MaterializeFederatedEvents(ctx, pair.Scoped, proj.ID, []string{ev.EventUID}))
		_, err = pair.Full.InsertRemoteEvent(ctx, fullProj.ID, ev)
		require.NoError(t, err)
		require.NoError(t, pair.Full.MaterializeFederatedProject(ctx, fullProj.ID))
		created[issueUIDs[i]] = true
		issueProj[issueUIDs[i]] = proj
	}

	// Insert a historical project.author_rewritten on projA so links authored by
	// "legacy-author" in projA before this clock get rewritten to "canonical-author"
	// during scoped link apply as well as full rebuild.
	rewriteClock := baseClock + 500
	rewriteEv := makeEventWithActor(pair.ProjA, pair.Scoped.InstanceUID(), "", "project.author_rewritten", "admin", map[string]any{
		"from": "legacy-author",
		"to":   "canonical-author",
	}, rewriteClock)
	require.NoError(t, pair.InsertLocalEvent(ctx, pair.Scoped, pair.ProjA, rewriteEv))
	require.NoError(t, pair.InsertLocalEvent(ctx, pair.Full, pair.FullProjA, rewriteEv))
	require.NoError(t, pair.Scoped.MaterializeFederatedProject(ctx, pair.ProjA.ID))
	require.NoError(t, pair.Full.MaterializeFederatedProject(ctx, pair.FullProjA.ID))

	linkTypes := []string{"parent", "blocks", "related"}

	for step := range 28 {
		// Read current live state so removals and cycle tests target REAL live edges.
		liveState, err := pair.SnapshotState(ctx, pair.Scoped, pair.ProjA, pair.ProjB)
		require.NoError(t, err)

		// Occasionally exercise AcknowledgeFederationPush deleting a spoke-owned snapshot.
		if len(localSnapshots) > 0 && rng.IntN(6) == 0 {
			snap := localSnapshots[0]
			localSnapshots = localSnapshots[1:]
			pushAckSeq++
			scopedErr := pair.Scoped.AcknowledgeFederationPush(ctx, snap.project.ID, pushAckSeq, []string{snap.uid})
			require.NoError(t, pair.DeleteEvent(ctx, pair.Full, snap.uid))
			fullErr := pair.Full.MaterializeFederatedProject(ctx, snap.fullPrj.ID)
			if fullErr == nil {
				other := pair.FullProjB
				if snap.fullPrj.ID == pair.FullProjB.ID {
					other = pair.FullProjA
				}
				fullErr = pair.Full.MaterializeFederatedProject(ctx, other.ID)
			}
			require.Equal(t, fullErr != nil, scopedErr != nil, "seed=%d step=%d ack error mismatch: scoped=%v full=%v", seed, step, scopedErr, fullErr)
			if scopedErr == nil {
				acceptedBatches++
				assertDiffStateEqual(ctx, t, pair, seed, step, "ack_snapshot")
			}
			continue
		}

		// Pick target project for this batch.
		proj, fullProj := pair.ProjA, pair.FullProjA
		otherProj := pair.ProjB
		if rng.IntN(2) == 1 {
			proj, fullProj = pair.ProjB, pair.FullProjB
			otherProj = pair.ProjA
		}
		origin := originA
		if rng.IntN(2) == 1 {
			origin = originB
		}

		// On step 14 (or earlier if a live parent edge exists and we have not yet
		// exercised a cycle), deliberately attempt a parent cycle reversing an
		// existing live parent edge and verify BOTH Scoped and Full reject with
		// ErrParentCycle.
		if cycleRejections == 0 && step >= 6 {
			var liveParents []ScopedDiffLink
			for _, l := range liveState.Links {
				if l.Type == "parent" {
					liveParents = append(liveParents, l)
				}
			}
			if len(liveParents) > 0 {
				edge := liveParents[rng.IntN(len(liveParents))]
				targetProj, targetFull := pair.ProjA, pair.FullProjA
				if p, ok := issueProj[edge.ToUID]; ok && p.ID == pair.ProjB.ID {
					targetProj, targetFull = pair.ProjB, pair.FullProjB
				}
				baseClock += 10
				cycleEv := makeEvent(targetProj, origin, edge.ToUID, "issue.linked", map[string]any{
					"issue_uid": edge.ToUID,
					"from_uid":  edge.ToUID,
					"to_uid":    edge.FromUID,
					"type":      "parent",
				}, baseClock)
				var scopedErr error
				if role == db.FederationRoleHub {
					var seq *int64
					if targetProj.ID == pair.ProjA.ID {
						seq = &seqA
					} else {
						seq = &seqB
					}
					*seq++
					_, scopedErr = pair.Scoped.IngestFederationEvents(ctx, db.FederationIngestParams{
						ProjectID:        targetProj.ID,
						SpokeInstanceUID: origin,
						EventFeatures:    db.SupportedEventFeatures,
						Events:           []db.FederationIngestEvent{{SourceEventID: *seq, Event: cycleEv}},
					})
				} else {
					_, err := pair.Scoped.InsertRemoteEvents(ctx, targetProj.ID, []db.RemoteEvent{cycleEv})
					require.NoError(t, err)
					scopedErr = db.MaterializeFederatedEvents(db.WithFederationPulledEventUIDs(ctx, []string{cycleEv.EventUID}), pair.Scoped, targetProj.ID, []string{cycleEv.EventUID})
					if scopedErr != nil {
						require.NoError(t, pair.DeleteEvent(ctx, pair.Scoped, cycleEv.EventUID))
					}
				}
				_, err := pair.Full.InsertRemoteEvents(ctx, targetFull.ID, []db.RemoteEvent{cycleEv})
				require.NoError(t, err)
				fullErr := pair.Full.MaterializeFederatedProject(ctx, targetFull.ID)
				if fullErr != nil {
					require.NoError(t, pair.DeleteEvent(ctx, pair.Full, cycleEv.EventUID))
				}
				require.ErrorIs(t, scopedErr, db.ErrParentCycle, "seed=%d step=%d scoped apply must reject deliberate parent cycle %s -> %s", seed, step, edge.ToUID, edge.FromUID)
				require.ErrorIs(t, fullErr, db.ErrParentCycle, "seed=%d step=%d full rebuild must reject deliberate parent cycle %s -> %s", seed, step, edge.ToUID, edge.FromUID)
				cycleRejections++
				assertDiffStateEqual(ctx, t, pair, seed, step, "deliberate_cycle")
				continue
			}
		}

		// On spoke topologies, occasionally insert a local-origin adoption snapshot
		// (which can later be acknowledged via AcknowledgeFederationPush).
		if role == db.FederationRoleSpoke && rng.IntN(7) == 0 {
			var existing []string
			for uid, p := range issueProj {
				if p.ID == proj.ID {
					existing = append(existing, uid)
				}
			}
			slices.Sort(existing)
			if len(existing) > 0 {
				uid := existing[rng.IntN(len(existing))]
				idx := slices.Index(issueUIDs, uid)
				baseClock += 10
				doc := randomBatchDoc(rng, uid, issueShorts[idx], issueUIDs, 1+rng.IntN(2), true)
				ev := makeEvent(proj, pair.Scoped.InstanceUID(), uid, "issue.snapshot", doc, baseClock)
				require.NoError(t, pair.InsertLocalEvent(ctx, pair.Scoped, proj, ev))
				scopedErr := db.MaterializeFederatedEvents(ctx, pair.Scoped, proj.ID, []string{ev.EventUID})
				require.NoError(t, pair.InsertLocalEvent(ctx, pair.Full, fullProj, ev))
				fullErr := pair.Full.MaterializeFederatedProject(ctx, fullProj.ID)
				if scopedErr != nil || fullErr != nil {
					require.Equal(t, errors.Is(fullErr, db.ErrParentCycle), errors.Is(scopedErr, db.ErrParentCycle),
						"seed=%d step=%d local snapshot error mismatch: scoped=%v full=%v", seed, step, scopedErr, fullErr)
					require.Equal(t, fullErr != nil, scopedErr != nil,
						"seed=%d step=%d local snapshot error presence mismatch: scoped=%v full=%v", seed, step, scopedErr, fullErr)
					require.NoError(t, pair.DeleteEvent(ctx, pair.Scoped, ev.EventUID))
					require.NoError(t, pair.DeleteEvent(ctx, pair.Full, ev.EventUID))
				} else {
					localSnapshots = append(localSnapshots, struct {
						project db.Project
						fullPrj db.Project
						uid     string
					}{project: proj, fullPrj: fullProj, uid: ev.EventUID})
					acceptedBatches++
					assertDiffStateEqual(ctx, t, pair, seed, step, "local_snapshot")
				}
				continue
			}
		}

		// Build a 1–3 event batch for proj (mix of creates, edits, live links,
		// live unlinks including reversed storage endpoints, live links_changed
		// removals/additions, snapshots, moves, soft-deletes, restores, and
		// out-of-order HLCs).
		batchSize := 1 + rng.IntN(3)
		batch := make([]db.RemoteEvent, 0, batchSize)
		hasMove := false
		batchCreated := map[string]bool{}
		var pendingCreated []struct {
			uid  string
			proj db.Project
		}
		var pendingMoved []struct {
			uid  string
			proj db.Project
		}

	batchLoop:
		for range batchSize {
			baseClock += 10
			evClock := baseClock
			actor := "tester"
			if rng.IntN(4) == 0 && baseClock > 9_000_000_000_030 {
				evClock = baseClock - int64(5+rng.IntN(25))
			}
			// Occasionally author a link before rewriteClock as "legacy-author"
			// to exercise scoped author rewriting.
			if proj.ID == pair.ProjA.ID && evClock < rewriteClock && rng.IntN(2) == 0 {
				actor = "legacy-author"
			}

			inProj := make([]string, 0, len(issueProj))
			for uid, p := range issueProj {
				if p.ID == proj.ID {
					inProj = append(inProj, uid)
				}
			}
			slices.Sort(inProj)

			uncreated := make([]string, 0, len(issueUIDs))
			for _, u := range issueUIDs {
				if !created[u] && !batchCreated[u] {
					uncreated = append(uncreated, u)
				}
			}

			op := rng.IntN(9)
			if len(inProj) == 0 {
				op = 0
			}

			switch op {
			case 0: // issue.created (linkless or with links, possibly deferred peers)
				if len(uncreated) == 0 {
					continue
				}
				uid := uncreated[rng.IntN(len(uncreated))]
				idx := slices.Index(issueUIDs, uid)
				numLinks := 0
				if rng.IntN(2) == 0 {
					numLinks = 1 + rng.IntN(2)
				}
				doc := randomBatchDoc(rng, uid, issueShorts[idx], issueUIDs, numLinks, role == db.FederationRoleSpoke)
				batch = append(batch, makeEventWithActor(proj, origin, uid, "issue.created", actor, doc, evClock))
				batchCreated[uid] = true
				pendingCreated = append(pendingCreated, struct {
					uid  string
					proj db.Project
				}{uid, proj})
			case 1: // issue.updated (linkless edit)
				uid := inProj[rng.IntN(len(inProj))]
				batch = append(batch, makeEvent(proj, origin, uid, "issue.updated", map[string]any{
					"issue_uid": uid,
					"title":     fmt.Sprintf("edit-%d-%d", step, rng.IntN(100)),
				}, evClock))
			case 2: // issue.linked (can target cross-project or deferred peer)
				uid := inProj[rng.IntN(len(inProj))]
				target := issueUIDs[rng.IntN(len(issueUIDs))]
				for target == uid {
					target = issueUIDs[rng.IntN(len(issueUIDs))]
				}
				from, to := uid, target
				if rng.IntN(3) == 0 {
					from, to = to, from
				}
				batch = append(batch, makeEventWithActor(proj, origin, uid, "issue.linked", actor, map[string]any{
					"issue_uid": uid,
					"from_uid":  from,
					"to_uid":    to,
					"type":      linkTypes[rng.IntN(len(linkTypes))],
				}, evClock))
			case 3: // issue.unlinked deliberately targeting a live link (including reversed storage endpoints)
				var liveCandidates []ScopedDiffLink
				for _, l := range liveState.Links {
					if issueProj[l.FromUID].ID == proj.ID || issueProj[l.ToUID].ID == proj.ID {
						liveCandidates = append(liveCandidates, l)
					}
				}
				if len(liveCandidates) > 0 {
					chosen := liveCandidates[rng.IntN(len(liveCandidates))]
					evIssue := chosen.FromUID
					fromField, toField := chosen.FromUID, chosen.ToUID
					if issueProj[chosen.ToUID].ID == proj.ID && (issueProj[chosen.FromUID].ID != proj.ID || rng.IntN(2) == 0) {
						// Record the unlink on the target issue with reversed from_uid/to_uid
						// while link_from_uid/link_to_uid name the real directional storage edge.
						evIssue = chosen.ToUID
						fromField, toField = chosen.ToUID, chosen.FromUID
					}
					p := map[string]any{
						"issue_uid":     evIssue,
						"from_uid":      fromField,
						"to_uid":        toField,
						"link_from_uid": chosen.FromUID,
						"link_to_uid":   chosen.ToUID,
						"type":          chosen.Type,
					}
					// Use monotonic baseClock so live unlinks actually win over prior links.
					batch = append(batch, makeEvent(proj, origin, evIssue, "issue.unlinked", p, baseClock))
					liveRemovalsAttempted++
					continue
				}
				uid := inProj[rng.IntN(len(inProj))]
				target := issueUIDs[rng.IntN(len(issueUIDs))]
				for target == uid {
					target = issueUIDs[rng.IntN(len(issueUIDs))]
				}
				p := map[string]any{
					"issue_uid":     uid,
					"from_uid":      uid,
					"to_uid":        target,
					"link_from_uid": uid,
					"link_to_uid":   target,
					"type":          linkTypes[rng.IntN(len(linkTypes))],
				}
				batch = append(batch, makeEvent(proj, origin, uid, "issue.unlinked", p, evClock))
			case 4: // issue.links_changed deliberately removing existing live links and adding new ones
				uid := inProj[rng.IntN(len(inProj))]
				p := map[string]any{"issue_uid": uid}
				removedLive := false
				for _, l := range liveState.Links {
					if l.FromUID == uid {
						switch l.Type {
						case "parent":
							if _, ok := p["parent_removed_uid"]; !ok {
								p["parent_removed_uid"] = l.ToUID
								removedLive = true
							}
						case "blocks":
							p["blocks_removed_uids"] = appendStringField(p, "blocks_removed_uids", l.ToUID)
							removedLive = true
						case "related":
							p["related_removed_uids"] = appendStringField(p, "related_removed_uids", l.ToUID)
							removedLive = true
						}
					} else if l.ToUID == uid {
						switch l.Type {
						case "blocks":
							p["blocked_by_removed_uids"] = appendStringField(p, "blocked_by_removed_uids", l.FromUID)
							removedLive = true
						case "related":
							p["related_removed_uids"] = appendStringField(p, "related_removed_uids", l.FromUID)
							removedLive = true
						}
					}
				}
				other := func() string {
					for {
						if cand := issueUIDs[rng.IntN(len(issueUIDs))]; cand != uid {
							return cand
						}
					}
				}
				if rng.IntN(2) == 0 {
					p["parent_set_uid"] = other()
				}
				for _, field := range []string{"blocks_added_uids", "blocked_by_added_uids", "related_added_uids"} {
					if rng.IntN(2) == 0 {
						p[field] = []string{other()}
					}
				}
				ts := evClock
				if removedLive {
					ts = baseClock
					liveRemovalsAttempted++
				}
				batch = append(batch, makeEventWithActor(proj, origin, uid, "issue.links_changed", actor, p, ts))
			case 5: // issue.snapshot (spoke pull accepts snapshots for existing issues; hub ingest requires snapshot-only adoption batches for new issues)
				if role == db.FederationRoleHub {
					if len(batch) > 0 || len(uncreated) == 0 {
						continue
					}
					uid := uncreated[rng.IntN(len(uncreated))]
					idx := slices.Index(issueUIDs, uid)
					numLinks := 0
					if rng.IntN(2) == 0 {
						numLinks = 1 + rng.IntN(2)
					}
					doc := randomBatchDoc(rng, uid, issueShorts[idx], issueUIDs, numLinks, role == db.FederationRoleSpoke)
					batch = append(batch, makeEvent(proj, origin, uid, "issue.snapshot", doc, evClock))
					batchCreated[uid] = true
					pendingCreated = append(pendingCreated, struct {
						uid  string
						proj db.Project
					}{uid, proj})
					break batchLoop
				}
				uid := inProj[rng.IntN(len(inProj))]
				idx := slices.Index(issueUIDs, uid)
				numLinks := 0
				if rng.IntN(2) == 0 {
					numLinks = 1 + rng.IntN(2)
				}
				doc := randomBatchDoc(rng, uid, issueShorts[idx], issueUIDs, numLinks, role == db.FederationRoleSpoke)
				batch = append(batch, makeEvent(proj, origin, uid, "issue.snapshot", doc, evClock))
			case 6: // issue.moved (proj -> otherProj on spoke topology, linkless or with snapshot links)
				if role != db.FederationRoleSpoke {
					continue
				}
				uid := inProj[rng.IntN(len(inProj))]
				idx := slices.Index(issueUIDs, uid)
				numLinks := 0
				if rng.IntN(2) == 0 {
					numLinks = 1
				}
				doc := randomBatchDoc(rng, uid, issueShorts[idx], issueUIDs, numLinks, role == db.FederationRoleSpoke)
				movePayload := map[string]any{
					"issue_uid":        uid,
					"from_project_uid": proj.UID,
					"from_short_id":    issueShorts[idx],
					"to_project_uid":   otherProj.UID,
					"to_short_id":      issueShorts[idx],
					"updated_at":       "2026-05-23T12:00:00.000Z",
					"snapshot":         doc,
				}
				batch = append(batch, makeEvent(otherProj, origin, uid, "issue.moved", movePayload, baseClock))
				hasMove = true
				pendingMoved = append(pendingMoved, struct {
					uid  string
					proj db.Project
				}{uid, otherProj})
			case 7: // issue.soft_deleted
				uid := inProj[rng.IntN(len(inProj))]
				batch = append(batch, makeEvent(proj, origin, uid, "issue.soft_deleted", map[string]any{
					"issue_uid":  uid,
					"deleted_at": "2026-05-23T12:00:00.000Z",
				}, evClock))
			case 8: // issue.restored
				uid := inProj[rng.IntN(len(inProj))]
				batch = append(batch, makeEvent(proj, origin, uid, "issue.restored", map[string]any{
					"issue_uid": uid,
				}, evClock))
			}
		}
		if len(batch) == 0 {
			continue
		}

		useHubIngest := role == db.FederationRoleHub
		var scopedErr error
		eventUIDs := make([]string, len(batch))
		for i, ev := range batch {
			eventUIDs[i] = ev.EventUID
		}

		if useHubIngest {
			ingestEvents := make([]db.FederationIngestEvent, len(batch))
			for i, ev := range batch {
				var seq *int64
				if proj.ID == pair.ProjA.ID {
					seq = &seqA
				} else {
					seq = &seqB
				}
				*seq++
				ingestEvents[i] = db.FederationIngestEvent{SourceEventID: *seq, Event: ev}
			}
			_, scopedErr = pair.Scoped.IngestFederationEvents(ctx, db.FederationIngestParams{
				ProjectID:        proj.ID,
				SpokeInstanceUID: origin,
				EventFeatures:    db.SupportedEventFeatures,
				Events:           ingestEvents,
			})
		} else {
			_, insertErr := pair.Scoped.InsertRemoteEvents(ctx, proj.ID, batch)
			require.NoError(t, insertErr, "seed=%d step=%d scoped InsertRemoteEvents", seed, step)
			pulledCtx := db.WithFederationPulledEventUIDs(ctx, eventUIDs)
			scopedErr = db.MaterializeFederatedEvents(pulledCtx, pair.Scoped, proj.ID, eventUIDs)
			if scopedErr != nil {
				for _, uid := range eventUIDs {
					require.NoError(t, pair.DeleteEvent(ctx, pair.Scoped, uid))
				}
			}
		}

		// Apply the exact same events to the twin full-rebuild store.
		_, fullInsertErr := pair.Full.InsertRemoteEvents(ctx, fullProj.ID, batch)
		require.NoError(t, fullInsertErr, "seed=%d step=%d full InsertRemoteEvents", seed, step)
		fullCtx := db.WithFederationPulledEventUIDs(ctx, eventUIDs)
		fullErr := pair.Full.MaterializeFederatedProject(fullCtx, fullProj.ID)
		if fullErr == nil && hasMove {
			otherFull := pair.FullProjB
			if fullProj.ID == pair.FullProjB.ID {
				otherFull = pair.FullProjA
			}
			fullErr = pair.Full.MaterializeFederatedProject(fullCtx, otherFull.ID)
		}
		if fullErr != nil {
			for _, uid := range eventUIDs {
				require.NoError(t, pair.DeleteEvent(ctx, pair.Full, uid))
			}
		}

		mode := "pull"
		if useHubIngest {
			mode = "hub_ingest"
		}
		require.Equal(t, fullErr != nil, scopedErr != nil,
			"seed=%d step=%d mode=%s error presence mismatch: scoped=%v full=%v", seed, step, mode, scopedErr, fullErr)
		if scopedErr != nil {
			require.Equal(t, errors.Is(fullErr, db.ErrParentCycle), errors.Is(scopedErr, db.ErrParentCycle),
				"seed=%d step=%d mode=%s cycle error mismatch: scoped=%v full=%v", seed, step, mode, scopedErr, fullErr)
			if errors.Is(scopedErr, db.ErrParentCycle) {
				cycleRejections++
			}
			continue
		}

		acceptedBatches++
		for _, c := range pendingCreated {
			created[c.uid] = true
			issueProj[c.uid] = c.proj
		}
		for _, m := range pendingMoved {
			issueProj[m.uid] = m.proj
		}

		assertDiffStateEqual(ctx, t, pair, seed, step, mode)
	}

	require.GreaterOrEqual(t, acceptedBatches, 10, "seed=%d must apply a meaningful number of accepted batches", seed)
	require.GreaterOrEqual(t, liveRemovalsAttempted, 1, "seed=%d must exercise live link removals", seed)
	require.GreaterOrEqual(t, cycleRejections, 1, "seed=%d must exercise parent cycle rejection equivalence", seed)
}

func appendStringField(m map[string]any, key, value string) []string {
	existing, _ := m[key].([]string)
	if !slices.Contains(existing, value) {
		existing = append(existing, value)
	}
	return existing
}

func randomBatchDoc(rng *rand.Rand, uid, shortID string, pool []string, numLinks int, allowIncomingParent bool) map[string]any {
	linkTypes := []string{"parent", "blocks", "related"}
	links := make([]map[string]any, 0, numLinks)
	for range numLinks {
		target := pool[rng.IntN(len(pool))]
		for target == uid {
			target = pool[rng.IntN(len(pool))]
		}
		lt := linkTypes[rng.IntN(len(linkTypes))]
		entry := map[string]any{
			"type":         lt,
			"to_issue_uid": target,
			"author":       "tester",
		}
		if rng.IntN(2) == 0 && (lt != "parent" || allowIncomingParent) {
			entry["incoming"] = true
		}
		links = append(links, entry)
	}
	return map[string]any{
		"uid":        uid,
		"short_id":   shortID,
		"title":      fmt.Sprintf("doc-%s", shortID),
		"body":       "",
		"author":     "tester",
		"status":     "open",
		"metadata":   map[string]any{},
		"created_at": "2026-05-23T12:00:00.000Z",
		"links":      links,
	}
}

func assertDiffStateEqual(
	ctx context.Context,
	t *testing.T,
	pair ScopedFederationDiffPair,
	seed uint64,
	step int,
	mode string,
) {
	t.Helper()
	got, err := pair.SnapshotState(ctx, pair.Scoped, pair.ProjA, pair.ProjB)
	require.NoError(t, err)
	want, err := pair.SnapshotState(ctx, pair.Full, pair.FullProjA, pair.FullProjB)
	require.NoError(t, err)
	require.Equal(t, want.Issues, got.Issues, "seed=%d step=%d mode=%s issue projection diverged", seed, step, mode)
	require.Equal(t, want.Links, got.Links, "seed=%d step=%d mode=%s link projection diverged", seed, step, mode)
}
