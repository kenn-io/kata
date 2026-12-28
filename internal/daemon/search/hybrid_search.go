package search

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	kitvec "go.kenn.io/kit/vector"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/embedding"
	"go.kenn.io/kata/internal/vector"
)

// HubSearchError is a failed search on the hub that owns the project.
type HubSearchError struct {
	Err         error
	Unreachable bool
}

func (e *HubSearchError) Error() string {
	if e.Unreachable {
		return "hub unreachable: " + e.Err.Error()
	}
	return "hub search failed: " + e.Err.Error()
}
func (e *HubSearchError) Unwrap() error { return e.Err }

// MarkEmbeddingUnavailable labels an auto search that ran lexically because
// the embedding index cannot be opened. Explicit modes are rejected earlier.
func MarkEmbeddingUnavailable(res *HybridResult, reason, mode string) {
	if reason != "" && (mode == "" || mode == "auto") {
		res.Degraded = true
		res.DegradedReason = reason
	}
}

// HybridParams selects the issues and the search mode of one query.
type HybridParams struct {
	Downloading     bool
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
	Hub             func(context.Context, HybridParams, int) ([]api.FederationSearchHit, bool, error)
	HubMode         *string // populated by Hub before it returns
	// EmbeddingProjectAllowed gates query embedding for the searched project.
	EmbeddingProjectAllowed func(context.Context, string) (bool, error)
}

// HybridResult is the ranked hits and how the search produced them.
type HybridResult struct {
	CandidateCapReached bool
	SemanticProbeFilled bool
	Mode                searchMode
	Degraded            bool
	DegradedReason      string
	Hits                []db.SearchCandidate
}

// queryEmbedTimeout bounds the single query-embed call so a hung embedder can
// never stall the request past a few seconds; the lexical leg, running
// concurrently, is unaffected.
const queryEmbedTimeout = 3 * time.Second

// fetchFloor and FetchCap bound the per-leg candidate depth. Each leg fetches
// max(probeLimit*3, fetchFloor) rows (capped at FetchCap) so RRF has enough
// overlap to fuse before the final truncation to the retrieval limit.
const fetchFloor = 50

// FetchCap is the largest first fetch of a leg. It is a var so that tests can
// reach it with a small corpus.
var FetchCap = 200

// cosineFloor drops weak vector hits so they do not pad results. Vectors are
// L2-normalized, so the dot product is cosine similarity in [-1, 1].
const cosineFloor = 0.3

// FilterCeilingReason reports when filters applied after KNN consume the whole
// KnnDeepLimit candidate ceiling and leave matching issues ranked beyond it.
// The results returned are real; the caller is told they may be incomplete.
const FilterCeilingReason = "search filters exhausted the semantic candidate ceiling; semantic results may be incomplete"

// SemanticCeilingReason reports a short probe caused by repeated matching passages.
const SemanticCeilingReason = "semantic search reached the candidate ceiling; results may be incomplete"

const scopedSemanticUnavailableReason = "semantic search is unavailable for issue-scoped credentials because the vector index cannot enforce the subtree candidate set"

// KnnDeepLimit caps the single retry when the next chunk can fill
// a gap or outrank the last result. The extra probe beyond
// this limit tells us whether filters may have hidden more matches.
var KnnDeepLimit = 1000 // var for tests, like FetchCap

// SetCandidateLimitsForTest replaces FetchCap and KnnDeepLimit until the test
// ends. The test must not run in parallel with other searches.
func SetCandidateLimitsForTest(t interface{ Cleanup(func()) }, fetchCap, knnDeepLimit int) {
	savedCap, savedDeep := FetchCap, KnnDeepLimit
	FetchCap, KnnDeepLimit = fetchCap, knnDeepLimit
	t.Cleanup(func() { FetchCap, KnnDeepLimit = savedCap, savedDeep })
}

// Hybrid runs the lexical and (when applicable) vector legs and merges
// them. Auto and hybrid can return keyword matches with a failure reason.
// Semantic requires the vector leg. Hybrid also reports local credential
// failures and hub throttling as errors.
func Hybrid(ctx context.Context, store db.Storage, idx *vector.Index, emb *embedding.Client, p HybridParams) (HybridResult, error) {
	// Credential failures must be explained even before an index is ready.
	// Otherwise retain the existing absent-index lexical-only contract.
	configured := p.Downloading || p.Hub != nil || emb != nil && (idx != nil || emb.CredentialHealth().Credential != "ok")
	mode, err := resolveMode(p.Requested, configured)
	if err != nil {
		return HybridResult{}, &ModeError{status: 400, msg: err.Error()}
	}
	scopedLexicalFallback := false
	if (p.AllowedIssueIDs != nil || p.IssueScope != nil) && (mode == ModeHybrid || mode == ModeSemantic) {
		if p.Requested == "hybrid" || p.Requested == "semantic" {
			return HybridResult{}, &ModeError{status: 503, msg: scopedSemanticUnavailableReason}
		}
		mode = ModeLexical
		scopedLexicalFallback = true
	}
	// Explicit modes enforce the candidate ceiling and forward hub throttling.
	strict := p.Requested == "hybrid" || p.Requested == "semantic"

	probeLimit := p.retrievalLimit()
	fetch := min(max(min(probeLimit, FetchCap)*3, fetchFloor), FetchCap)

	// Lexical leg (skip for explicit semantic). It runs in a goroutine so the
	// vector leg's embed round-trip never blocks FTS.
	var lexical []db.SearchCandidate
	lexErrCh := make(chan error, 1)
	if mode != ModeSemantic {
		go func() {
			c, e := store.SearchFTS(ctx, db.SearchFTSParams{
				ProjectID: p.ProjectID, Query: p.Query, Limit: fetch, IncludeDeleted: p.IncludeDeleted,
				Labels: p.Labels, ExcludeLabels: p.ExcludeLabels, Status: p.Status,
				CurrentProjectClosesOnly: httpd.HostAccessGoverns(ctx),
				AllowedIssueIDs:          p.AllowedIssueIDs,
				IssueScope:               p.IssueScope,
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
	if p.Downloading && p.Hub == nil && mode != ModeLexical {
		vecErr = errors.New("downloading the local search model")
	} else if mode == ModeHybrid || mode == ModeSemantic {
		vector, vecBounded, vecErr = runVectorLeg(ctx, store, idx, emb, p, fetch)
	}

	if e := <-lexErrCh; e != nil {
		return HybridResult{}, &ModeError{status: 500, msg: e.Error()}
	}

	if vecErr != nil {
		if busy := httpd.ForwardedHubBusy(vecErr); strict && busy != nil {
			return HybridResult{}, busy
		}
		_, credential := errors.AsType[*embedding.CredentialError](vecErr)
		if p.Requested == "semantic" || p.Requested == "hybrid" && credential {
			status := 503
			if credential {
				status = 400
			}
			code := ""
			if hubErr, ok := errors.AsType[*HubSearchError](vecErr); ok {
				status = 503
				code = "hub_search_failed"
				if hubErr.Unreachable {
					code = "hub_unreachable"
				}
			}
			return HybridResult{}, &ModeError{status: status, msg: vecErr.Error(), Code: code}
		}
		return HybridResult{
			Mode: ModeLexical, Degraded: true, DegradedReason: vecErr.Error(),
			Hits: truncate(lexical, probeLimit),
		}, nil
	}
	// Only filters can make an explicit mode fail with a short page. The hub
	// reports bounded for filters, including locally deleted hits on the spoke.
	// Repeated chunks alone can leave a short page usable but incomplete.
	filterCeiling := vecBounded && (p.Hub != nil || p.Status != "" || len(p.Labels) > 0 || len(p.ExcludeLabels) > 0)
	if filterCeiling && strict && len(vector) < p.Limit {
		return HybridResult{}, &ModeError{status: 503, msg: FilterCeilingReason}
	}

	var res HybridResult
	switch mode {
	case ModeLexical:
		res = HybridResult{Mode: ModeLexical, Hits: truncate(lexical, probeLimit)}
	case ModeSemantic:
		res = HybridResult{Mode: ModeSemantic, Hits: truncate(vector, probeLimit)}
	default: // hybrid
		if p.HubMode != nil && *p.HubMode == string(ModeLexical) {
			res = HybridResult{Mode: ModeLexical, Hits: mergeLexical(lexical, vector, probeLimit)}
			break
		}
		hits, err := mergeRRF(lexical, vector, probeLimit)
		if err != nil {
			return HybridResult{}, err
		}
		res = HybridResult{Mode: ModeHybrid, Hits: hits}
	}
	// The merged list can exceed the cap even when both legs ran out of matches.
	res.CandidateCapReached = len(lexical) >= FetchCap || len(vector) >= FetchCap
	res.SemanticProbeFilled = len(vector) >= probeLimit
	if scopedLexicalFallback {
		res.Degraded = true
		res.DegradedReason = scopedSemanticUnavailableReason
	}
	// Even a full page can fall short of the one-row retrieval probe.
	if vecBounded {
		res.Degraded, res.DegradedReason = true, SemanticCeilingReason
		if filterCeiling {
			res.DegradedReason = FilterCeilingReason
		}
	}
	return res, nil
}

func (p HybridParams) retrievalLimit() int {
	if p.ProbeLimit > 0 {
		return p.ProbeLimit
	}
	return p.Limit
}

// runVectorLeg embeds the query, KNN-searches the active generation, rolls
// chunk hits up to issues, and hydrates them against live canonical rows. The
// index is daemon-global while search is project-scoped, so the leg fetches a
// FetchCap raw window, filters by project and liveness afterwards, and retries
// once at KnnDeepLimit when another chunk could improve the result;
// hydrating against kata.db (not the sidecar) preserves the guarantee that
// soft-deleted or purged issues never leak, whatever the sidecar holds.
//
// The second return reports when filters or repeated chunks consumed the
// candidate window before the leg could fill the retrieval probe.
func runVectorLeg(ctx context.Context, store db.Storage, idx *vector.Index, emb *embedding.Client, p HybridParams, fetch int) ([]db.SearchCandidate, bool, error) {
	project, err := store.ProjectByID(ctx, p.ProjectID)
	if err != nil {
		return nil, false, err
	}
	if err := httpd.AuthorizeProjectTarget(ctx, project.UID); err != nil {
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
		hits, bounded, err := p.Hub(ctx, p, FetchCap)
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
		bounded = bounded || (deleted && len(hits) == FetchCap && len(candidates) < p.retrievalLimit())
		return candidates, bounded, nil
	}
	key, query, err := EmbedQuery(ctx, idx, emb, p.Query)
	if err != nil {
		return nil, false, err
	}
	return QueryIndex(ctx, store, idx, key, query, p, fetch)
}

// EmbedQuery embeds text for a search of the returned active generation.
func EmbedQuery(ctx context.Context, idx *vector.Index, emb *embedding.Client, text string) (string, kitvec.Vector, error) {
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

// QueryIndex ranks the generation's chunks against query within the
// projects ctx admits, then hydrates and filters them by p.
func QueryIndex(ctx context.Context, store db.Storage, idx *vector.Index, key string, query kitvec.Vector, p HybridParams, fetch int) ([]db.SearchCandidate, bool, error) {
	if fetch <= 0 {
		return nil, false, nil
	}
	labels := newLabelFilter(p.Labels, p.ExcludeLabels)
	read := func(depth int) ([]kitvec.Hit[string], float32, error) {
		issues, err := idx.QueryWithProbe(ctx, key, query, depth)
		if err != nil {
			return nil, 0, err
		}
		comments, err := idx.QueryCommentsWithProbe(ctx, key, query, depth)
		if err != nil {
			return nil, 0, err
		}
		return append(issues.Hits, comments.Hits...), max(issues.ProbeScore, comments.ProbeScore), nil
	}
	hits, next, err := read(FetchCap)
	if err != nil {
		return nil, false, err
	}
	out, err := hydrateVectorHits(ctx, store, hits, p, fetch, labels)
	if err != nil {
		return nil, false, err
	}
	if next >= cosineFloor && (len(out) < fetch || float64(next) > out[len(out)-1].Score) {
		hits, deepNext, err := read(KnnDeepLimit)
		if err != nil {
			return nil, false, err
		}
		out, err = hydrateVectorHits(ctx, store, hits, p, fetch, labels)
		if err != nil {
			return nil, false, err
		}
		// Still short of the retrieval probe, off a deep batch the index filled
		// completely and its extra probe remained relevant: matching
		// issues may sit past KnnDeepLimit. A missing or below-floor probe makes
		// the short result exact instead.
		if deepNext >= cosineFloor && len(out) < p.retrievalLimit() {
			return out, true, nil
		}
	}
	return out, false, nil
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
func hydrateVectorHits(ctx context.Context, store db.Storage, hits []kitvec.Hit[string], p HybridParams, fetch int, labels labelFilter) ([]db.SearchCandidate, error) {
	hits, err := kitvec.RollupByDocument(hits)
	if err != nil {
		return nil, err
	}
	candidates := make([]db.SearchCandidate, 0, min(fetch, len(hits)))
	var allowed map[int64]struct{}
	if p.AllowedIssueIDs != nil {
		allowed = make(map[int64]struct{}, len(p.AllowedIssueIDs))
		for _, issueID := range p.AllowedIssueIDs {
			allowed[issueID] = struct{}{}
		}
	}
	for i, h := range hits {
		if h.Score < cosineFloor {
			hits = hits[:i]
			break
		}
	}
	for batch := range slices.Chunk(hits, fetch) {
		uids := make([]string, len(batch))
		for i, h := range batch {
			uids[i] = h.Doc
		}
		issues, err := store.IssuesByUIDs(ctx, uids, db.IncludeDeletedNo)
		if err != nil {
			return nil, err
		}
		var issueIDs []int64
		for _, h := range batch {
			iss, ok := issues[h.Doc]
			if !ok || iss.ProjectID != p.ProjectID || (p.Status != "" && iss.Status != p.Status) {
				delete(issues, h.Doc)
				continue
			}
			if allowed != nil {
				if _, ok := allowed[iss.ID]; !ok {
					delete(issues, h.Doc)
					continue
				}
			}
			if !labels.empty() {
				issueIDs = append(issueIDs, iss.ID)
			}
		}
		byIssue, err := store.LabelsByIssues(ctx, p.ProjectID, issueIDs)
		if err != nil {
			return nil, err
		}
		// Walk the ranked hits, not the map, to preserve score ties.
		for _, h := range batch {
			iss, ok := issues[h.Doc]
			if !ok || !labels.matches(byIssue[iss.ID]) {
				continue
			}
			candidates = append(candidates, db.SearchCandidate{
				Issue: iss, Score: float64(h.Score), MatchedIn: []string{"semantic"},
			})
			if len(candidates) == fetch {
				return candidates, nil
			}
		}
	}
	return candidates, nil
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

// ModeError carries an HTTP status for the handler to translate.
type ModeError struct {
	status int
	msg    string
	Code   string
}

func (e *ModeError) Error() string { return e.msg }

// Status returns the HTTP status for the error.
func (e *ModeError) Status() int { return e.status }
