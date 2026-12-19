package daemon

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/vector"
	kitvec "go.kenn.io/kit/vector"
)

type hybridParams struct {
	Status          string
	ProjectID       int64
	Query           string
	Limit           int // requested result count
	ProbeLimit      int // retrieval count, including any one-row pagination lookahead
	IncludeDeleted  bool
	Requested       string // raw mode param
	Labels          []string
	ExcludeLabels   []string
	AllowedIssueIDs []int64
	IssueScope      *db.APITokenScope
	Hub             func(context.Context, hybridParams, int) ([]api.FederationSearchHit, bool, error)
	HubMode         *string // populated by Hub before it returns
	// EmbeddingProjectAllowed gates query embedding for the searched project.
	EmbeddingProjectAllowed func(context.Context, string) (bool, error)
	// Tests can exercise both candidate windows with small indexes.
	initialDepth int
	deepDepth    int
}

type hybridResult struct {
	Mode           searchMode
	Degraded       bool
	DegradedReason string
	Hits           []db.SearchCandidate
}

// queryEmbedTimeout bounds the single query-embed call so a hung embedder can
// never stall the request past a few seconds; the lexical leg, running
// concurrently, is unaffected.
const queryEmbedTimeout = 3 * time.Second

// fetchFloor and fetchCap bound the per-leg candidate depth. Each leg fetches
// max(probeLimit*3, fetchFloor) rows (capped at fetchCap) so RRF has enough
// overlap to fuse before the final truncation to the retrieval limit.
const (
	fetchFloor = 50
	fetchCap   = 200
)

// cosineFloor drops weak vector hits so they do not pad results. Vectors are
// L2-normalized, so the dot product is cosine similarity in [-1, 1].
const cosineFloor = 0.3

// Many chunks can map to the same issue even without search filters.
const candidateCeilingReason = "semantic candidate ceiling reached. Results may be incomplete"
const filterCeilingReason = "search filters exhausted the semantic candidate ceiling; semantic results may be incomplete"

func (p hybridParams) ceilingReason() string {
	if p.Hub != nil || p.Status != "" || len(p.Labels)+len(p.ExcludeLabels) > 0 {
		return filterCeilingReason
	}
	return candidateCeilingReason
}

const scopedSemanticUnavailableReason = "semantic search is unavailable for issue-scoped credentials because the vector index cannot enforce the subtree candidate set"

// knnDeepLimit is the candidate depth of the single retry the vector leg makes
// when the first fetchCap-deep KNN batch comes back full but yields too few
// in-project hits (the index is daemon-global, so another project's chunks
// can crowd out the requested project). The vector layer also returns the
// score of one candidate beyond this window as metadata: an exact-size corpus
// or a probe below cosineFloor proves no relevant candidate was hidden by the
// ceiling. Hydration still considers at most knnDeepLimit hits.
const knnDeepLimit = 1000

func (p hybridParams) depths() (initial, deep int) {
	return cmp.Or(p.initialDepth, fetchCap), cmp.Or(p.deepDepth, knnDeepLimit)
}

// hybridSearch runs the lexical and (when applicable) vector legs and merges
// them. The lexical leg never waits on the embedder. A vector-leg failure in
// an auto/hybrid request degrades to lexical with a reason; an explicit
// hybrid/semantic request that cannot run returns a *modeError for the handler
// to map to 400 (unconfigured) or 503 (leg failure).
func hybridSearch(ctx context.Context, store db.Storage, idx *vector.Index, emb *embedding.Client, p hybridParams) (hybridResult, error) {
	// Credential failures must be explained even before an index is ready.
	// Otherwise retain the existing absent-index lexical-only contract.
	configured := p.Hub != nil || emb != nil && (idx != nil || emb.CredentialHealth().Credential != "ok")
	mode, err := resolveMode(p.Requested, configured)
	if err != nil {
		return hybridResult{}, &modeError{status: 400, msg: err.Error()}
	}
	scopedLexicalFallback := false
	if (p.AllowedIssueIDs != nil || p.IssueScope != nil) && (mode == modeHybrid || mode == modeSemantic) {
		if p.Requested == "hybrid" || p.Requested == "semantic" {
			return hybridResult{}, &modeError{status: 503, msg: scopedSemanticUnavailableReason}
		}
		mode = modeLexical
		scopedLexicalFallback = true
	}
	// strict = the caller explicitly asked for a leg that must run; a failure
	// is 503, not a silent degrade. auto-resolved hybrid is not strict.
	strict := p.Requested == "hybrid" || p.Requested == "semantic"

	probeLimit := p.retrievalLimit()
	initial, _ := p.depths()
	fetch := min(max(probeLimit*3, fetchFloor), initial)

	// Lexical leg (skip for explicit semantic). It runs in a goroutine so the
	// vector leg's embed round-trip never blocks FTS.
	var lexical []db.SearchCandidate
	lexErrCh := make(chan error, 1)
	if mode != modeSemantic {
		go func() {
			c, e := store.SearchFTS(ctx, db.SearchFTSParams{
				ProjectID: p.ProjectID, Query: p.Query, Limit: fetch, IncludeDeleted: p.IncludeDeleted,
				Labels: p.Labels, ExcludeLabels: p.ExcludeLabels, Status: p.Status,
				AllowedIssueIDs: p.AllowedIssueIDs,
				IssueScope:      p.IssueScope,
			})
			lexical = c
			lexErrCh <- e
		}()
	} else {
		lexErrCh <- nil
	}

	// Vector leg.
	var vector []db.SearchCandidate
	var vecBounded bool
	var vecErr error
	if mode == modeHybrid || mode == modeSemantic {
		vector, vecBounded, vecErr = runVectorLeg(ctx, store, idx, emb, p, fetch)
	}

	if e := <-lexErrCh; e != nil {
		return hybridResult{}, &modeError{status: 500, msg: e.Error()}
	}

	// Handle vector-leg failure. Explicit hybrid/semantic → 503; auto → degrade
	// to lexical, labeled (keeps "silent-but-labeled" honest).
	if vecErr != nil {
		if strict {
			if busy := forwardedHubBusy(vecErr); busy != nil {
				return hybridResult{}, busy
			}
			status := 503
			if _, ok := errors.AsType[*embedding.CredentialError](vecErr); ok {
				status = 400
			}
			code := ""
			if hubErr, ok := errors.AsType[*hubSearchError](vecErr); ok {
				status = 503
				code = "hub_search_failed"
				if hubErr.unreachable {
					code = "hub_unreachable"
				}
			}
			return hybridResult{}, &modeError{status: status, msg: vecErr.Error(), code: code}
		}
		return hybridResult{
			Mode: modeLexical, Degraded: true, DegradedReason: vecErr.Error(),
			Hits: truncate(lexical, probeLimit),
		}, nil
	}
	// A deep candidate ceiling only makes an explicit mode unavailable when
	// the vector leg cannot fill the requested page. A one-row retrieval probe
	// may still fall short while the requested page itself is usable.
	if vecBounded && strict && len(vector) < p.Limit {
		return hybridResult{}, &modeError{status: 503, msg: p.ceilingReason()}
	}

	var res hybridResult
	switch mode {
	case modeLexical:
		res = hybridResult{Mode: modeLexical, Hits: truncate(lexical, probeLimit)}
	case modeSemantic:
		res = hybridResult{Mode: modeSemantic, Hits: truncate(vector, probeLimit)}
	default: // hybrid
		if p.HubMode != nil && *p.HubMode == string(modeLexical) {
			res = hybridResult{Mode: modeLexical, Hits: mergeLexical(lexical, vector, probeLimit)}
			break
		}
		hits, err := mergeRRF(lexical, vector, probeLimit)
		if err != nil {
			return hybridResult{}, err
		}
		res = hybridResult{Mode: modeHybrid, Hits: hits}
	}
	if scopedLexicalFallback {
		res.Degraded = true
		res.DegradedReason = scopedSemanticUnavailableReason
	}
	// Even a full page may have an uncertain order when either source
	// has more matches beyond its candidate window.
	if vecBounded {
		res.Degraded = true
		res.DegradedReason = p.ceilingReason()
	}
	return res, nil
}

func (p hybridParams) retrievalLimit() int {
	if p.ProbeLimit > 0 {
		return p.ProbeLimit
	}
	return p.Limit
}

// runVectorLeg embeds the query, KNN-searches the active generation, rolls
// chunk hits up to issues, and hydrates them against live canonical rows. The
// index is daemon-global while search is project-scoped, so the leg fetches a
// fetchCap raw window, filters by project and liveness afterwards, and retries
// once at knnDeepLimit when that window has more candidates but filters short;
// hydrating against kata.db (not the sidecar) preserves the guarantee that
// soft-deleted or purged issues never leak, whatever the sidecar holds.
//
// The second return reports that the deep candidate ceiling may have
// affected the number or order of the results.
func runVectorLeg(ctx context.Context, store db.Storage, idx *vector.Index, emb *embedding.Client, p hybridParams, fetch int) ([]db.SearchCandidate, bool, error) {
	project, err := store.ProjectByID(ctx, p.ProjectID)
	if err != nil {
		return nil, false, err
	}
	if err := authorizeProjectTarget(ctx, project.UID); err != nil {
		return nil, false, err
	}
	// The vector index ranks only the searched project's chunks, so another
	// project's closer chunks cannot starve this one out of the window.
	ctx = db.WithAuthorizedProjects(ctx, []string{project.UID})
	if p.EmbeddingProjectAllowed != nil {
		allowed, err := p.EmbeddingProjectAllowed(ctx, project.UID)
		if err != nil || !allowed {
			return nil, false, errors.New("semantic search is unavailable for this project")
		}
	}
	if p.Hub != nil {
		hits, bounded, err := p.Hub(ctx, p, fetchCap)
		if err != nil {
			return nil, false, err
		}
		uids := make([]string, 0, len(hits))
		for _, hit := range hits {
			uids = append(uids, hit.Issue.UID)
		}
		localIssues, err := store.IssuesByUIDs(ctx, uids, db.IncludeDeletedYes)
		if err != nil {
			return nil, false, err
		}
		candidates := make([]db.SearchCandidate, 0, min(fetch, len(hits)))
		deleted := false
		for _, hit := range hits {
			local, found := localIssues[hit.Issue.UID]
			if found && local.DeletedAt != nil {
				deleted = true
				continue
			}
			issue := hit.Issue
			issue.ID, issue.ProjectID = 0, p.ProjectID
			if found {
				issue.ID = local.ID
				issue.ShortID = local.ShortID
			} else {
				issue.ShortID = issue.UID
			}
			matched := hit.MatchedIn
			if matched == nil {
				matched = []string{"semantic"}
			}
			candidates = append(candidates, db.SearchCandidate{Issue: issue, Score: hit.Score, MatchedIn: matched, Remote: true})
			if len(candidates) == fetch {
				break
			}
		}
		bounded = bounded || (deleted && len(hits) == fetchCap && len(candidates) < p.retrievalLimit())
		return candidates, bounded, nil
	}
	key, query, err := embedSearchQuery(ctx, idx, emb, p.Query)
	if err != nil {
		return nil, false, err
	}
	return searchVectorIndex(ctx, store, idx, key, query, p, fetch)
}

// embedSearchQuery embeds text for a search of the returned active generation.
func embedSearchQuery(ctx context.Context, idx *vector.Index, emb *embedding.Client, text string) (string, kitvec.Vector, error) {
	if err := emb.MissingCredentialError(); err != nil {
		return "", nil, err
	}
	if idx == nil {
		if h := emb.CredentialHealth(); h.Credential != "ok" {
			return "", nil, &embedding.CredentialError{Reason: h.CredentialReason}
		}
		return "", nil, errors.New("vector index unavailable")
	}
	key, ok, err := idx.ActiveGeneration(ctx)
	if err != nil {
		return "", nil, err
	}
	if !ok {
		if h := emb.CredentialHealth(); h.Credential != "ok" {
			return "", nil, &embedding.CredentialError{Reason: h.CredentialReason}
		}
		return "", nil, errors.New("no active embedding generation (backfill in progress)")
	}
	// The active generation must match the configured embedder's fingerprint.
	// After an embedding configuration change the old generation keeps its
	// vectors while the new one backfills. Scoring a query against vectors
	// from another configuration can yield meaningless scores or a dimension
	// error, so the leg is unavailable until cutover.
	matches, err := emb.Space().Matches(key)
	if err != nil {
		return "", nil, err
	}
	if !matches || key != emb.Generation().Fingerprint() {
		if h := emb.CredentialHealth(); h.Credential != "ok" {
			return "", nil, &embedding.CredentialError{Reason: h.CredentialReason}
		}
		return "", nil, errors.New("embedding configuration changed; new index is backfilling")
	}
	ectx, cancel := context.WithTimeout(ctx, queryEmbedTimeout)
	defer cancel()
	vecs, err := emb.EmbedQuery(ectx, []string{text})
	if err != nil {
		return "", nil, err
	}
	return key, kitvec.Vector(vecs[0]), nil
}

// searchVectorIndex ranks the generation's chunks against query within the
// projects ctx admits, then hydrates and filters them by p.
func searchVectorIndex(ctx context.Context, store db.Storage, idx *vector.Index, key string, query kitvec.Vector, p hybridParams, fetch int) ([]db.SearchCandidate, bool, error) {
	labels := newLabelFilter(p.Labels, p.ExcludeLabels)
	// Share the query embedding and roll both sources up together before
	// hydration. An issue with many matching comments still gets one RRF rank.
	read := func(depth int) (vector.QueryWindow, vector.QueryWindow, []db.SearchCandidate, error) {
		issues, err := idx.QueryWithProbe(ctx, key, query, depth)
		if err != nil {
			return issues, vector.QueryWindow{}, nil, err
		}
		comments, err := idx.QueryCommentsWithProbe(ctx, key, query, depth)
		if err != nil {
			return issues, comments, nil, err
		}
		out, err := hydrateVectorHits(ctx, store, append(issues.Hits, comments.Hits...), p, fetch, labels)
		return issues, comments, out, err
	}
	initial, deep := p.depths()
	issues, comments, out, err := read(initial)
	if err != nil {
		return nil, false, err
	}
	// Preserve the issue-only retry when a full raw window filters short.
	// Comment queries filter before LIMIT, so only a probe can hide more.
	retry := len(out) < fetch && (len(issues.Hits) == initial || issues.HasProbe)
	if !retry && !mergedProbeCanChange(issues, comments, out, fetch) {
		return out, false, nil
	}
	issues, comments, out, err = read(deep)
	if err != nil {
		return nil, false, err
	}
	limit := p.retrievalLimit()
	if (p.Status != "" || !labels.empty()) && len(out) < limit && issues.HasProbe && issues.ProbeScore >= cosineFloor {
		return out, true, nil
	}
	// Hybrid fusion can promote a lexical match anywhere in the vector
	// leg. Semantic search only needs the requested page and lookahead.
	if p.Requested != "semantic" {
		limit = fetch
	}
	return out, mergedProbeCanChange(issues, comments, out, limit), nil
}

// A probe bounds the unseen scores in its own window. Both bounds must
// fall strictly below the merged cutoff because tied parents can reorder.
func mergedProbeCanChange(issues, comments vector.QueryWindow, out []db.SearchCandidate, limit int) bool {
	if len(comments.Hits) == 0 || limit <= 0 {
		return false
	}
	canChange := func(w vector.QueryWindow) bool {
		return w.HasProbe && w.ProbeScore >= cosineFloor &&
			(len(out) < limit || float64(w.ProbeScore) >= out[limit-1].Score)
	}
	return canChange(issues) || canChange(comments)
}

// hydrateVectorHits rolls chunk hits up to issues and hydrates them against
// live canonical rows, filtering by project, status, and labels, stopping at the cosine
// floor or fetch collected candidates. Filters are checked before a candidate
// counts toward fetch, so a filtered leg keeps scanning the batch rather than
// stopping on rows it is about to drop. The lexical leg gets the same
// predicates in SQL; here the KNN has already run, so the check is per
// surviving issue. The vector leg serves live issues only — even
// for include_deleted searches: soft-deleted issues leave the index at the
// next mirror refresh, and this filter enforces the same contract per
// request in the window before that refresh runs (include_deleted ranks
// deleted issues through the lexical leg alone).
func hydrateVectorHits(ctx context.Context, store db.Storage, hits []kitvec.Hit[string], p hybridParams, fetch int, labels labelFilter) ([]db.SearchCandidate, error) {
	hits, err := kitvec.RollupByDocument(hits)
	if err != nil {
		return nil, err
	}
	candidates := make([]db.SearchCandidate, 0, min(fetch, len(hits)))
	var issueIDs []int64
	var allowed map[int64]struct{}
	if p.AllowedIssueIDs != nil {
		allowed = make(map[int64]struct{}, len(p.AllowedIssueIDs))
		for _, issueID := range p.AllowedIssueIDs {
			allowed[issueID] = struct{}{}
		}
	}
	uids := make([]string, 0, len(hits))
	for _, h := range hits {
		if h.Score < cosineFloor {
			break // hits are sorted by score descending
		}
		uids = append(uids, h.Doc)
	}
	// Only label filtering needs the entire window. Otherwise load one
	// page at a time so a deep retry need not read every issue body.
	batchSize := fetch
	if !labels.empty() {
		batchSize = len(uids)
		issueIDs = make([]int64, 0, min(fetch, len(uids)))
	}
	var issues map[string]db.Issue
	for i, uid := range uids {
		if i%batchSize == 0 {
			issues, err = store.IssuesByUIDs(ctx, uids[i:min(i+batchSize, len(uids))], db.IncludeDeletedNo)
			if err != nil {
				return nil, err
			}
		}
		iss, ok := issues[uid]
		if !ok || iss.ProjectID != p.ProjectID || (p.Status != "" && iss.Status != p.Status) {
			continue
		}
		if allowed != nil {
			if _, ok := allowed[iss.ID]; !ok {
				continue
			}
		}
		candidates = append(candidates, db.SearchCandidate{
			Issue: iss, Score: float64(hits[i].Score), MatchedIn: []string{"semantic"},
		})
		if labels.empty() {
			if len(candidates) == fetch {
				break
			}
			continue
		}
		issueIDs = append(issueIDs, iss.ID)
	}
	if labels.empty() || len(candidates) == 0 {
		return candidates, nil
	}
	byIssue, err := store.LabelsByIssues(ctx, p.ProjectID, issueIDs)
	if err != nil {
		return nil, err
	}
	out := make([]db.SearchCandidate, 0, min(fetch, len(candidates)))
	for _, candidate := range candidates {
		if !labels.matches(byIssue[candidate.Issue.ID]) {
			continue
		}
		out = append(out, candidate)
		if len(out) == fetch {
			break
		}
	}
	return out, nil
}

// labelFilter is a request's label predicates in the canonical lowercase form
// stored labels already use. The zero value matches every issue, so the
// unfiltered vector leg pays nothing for it.
type labelFilter struct {
	require []string
	exclude []string
}

func newLabelFilter(require, exclude []string) labelFilter {
	return labelFilter{require: lowerAll(require), exclude: lowerAll(exclude)}
}

func lowerAll(labels []string) []string {
	if len(labels) == 0 {
		return nil
	}
	out := make([]string, len(labels))
	for i, l := range labels {
		out[i] = strings.ToLower(l)
	}
	return out
}

func (f labelFilter) empty() bool { return len(f.require) == 0 && len(f.exclude) == 0 }

// matches reports whether an issue carrying the given labels survives the
// filter: every required label present (AND), no excluded label present.
func (f labelFilter) matches(labels []string) bool {
	for _, l := range f.require {
		if !slices.Contains(labels, l) {
			return false
		}
	}
	for _, l := range f.exclude {
		if slices.Contains(labels, l) {
			return false
		}
	}
	return true
}

func truncate(c []db.SearchCandidate, limit int) []db.SearchCandidate {
	if limit > 0 && len(c) > limit {
		return c[:limit]
	}
	return c
}

// modeError carries an HTTP status for the handler to translate.
type modeError struct {
	status int
	msg    string
	code   string
}

func (e *modeError) Error() string { return e.msg }
func (e *modeError) Status() int   { return e.status }
