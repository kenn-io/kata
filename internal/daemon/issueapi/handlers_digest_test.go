package issueapi_test

import (
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// digestActor is the per-actor slice in the digest response: totals plus a
// per-issue action sequence.
type digestActor struct {
	Actor  string `json:"actor"`
	Totals struct {
		Created   int `json:"created"`
		Closed    int `json:"closed"`
		Commented int `json:"commented"`
		Labeled   int `json:"labeled"`
		Assigned  int `json:"assigned"`
		Linked    int `json:"linked"`
		Unblocked int `json:"unblocked"`
	} `json:"totals"`
	Issues []struct {
		IssueShortID string   `json:"issue_short_id"`
		Actions      []string `json:"actions"`
	} `json:"issues"`
}

// digestBody is the decoded shape used by the digest tests. Fields are a
// superset of what each individual test asserts; missing fields decode as
// zero values.
type digestBody struct {
	EventCount int   `json:"event_count"`
	ProjectID  int64 `json:"project_id"`
	Totals     struct {
		Created         int `json:"created"`
		Closed          int `json:"closed"`
		Commented       int `json:"commented"`
		Labeled         int `json:"labeled"`
		Assigned        int `json:"assigned"`
		Unassigned      int `json:"unassigned"`
		Other           int `json:"other"`
		PrioritySet     int `json:"priority_set"`
		PriorityCleared int `json:"priority_cleared"`
		Linked          int `json:"linked"`
		Unlinked        int `json:"unlinked"`
		Unblocked       int `json:"unblocked"`
	} `json:"totals"`
	Actors []digestActor `json:"actors"`
}

func TestDigestClassifiesAssignmentRenewalAndExpiry(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")
	issueID := daemontest.CreateIssueAs(t, env, pid, "operator", "timed assignment")
	issue, err := env.DB.IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	now := time.Now().UTC()
	_, err = env.DB.ClaimOwner(t.Context(), db.ClaimOwnerParams{
		IssueID: issue.ID, Actor: "worker", TTL: 5 * time.Minute, Now: now.Add(-3 * time.Minute),
	})
	require.NoError(t, err)
	_, err = env.DB.ClaimOwner(t.Context(), db.ClaimOwnerParams{
		IssueID: issue.ID, Actor: "worker", TTL: time.Minute, Now: now.Add(-2 * time.Minute),
	})
	require.NoError(t, err)
	_, err = env.DB.ExpireAssignments(t.Context(), db.ExpireAssignmentsParams{
		ProjectID: pid, Now: now, Limit: 10,
	})
	require.NoError(t, err)

	digest := fetchDigest(t, env, pid, now.Add(-time.Hour).Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339))

	assert.Equal(t, 2, digest.Totals.Assigned)
	assert.Equal(t, 1, digest.Totals.Unassigned)
	assert.Zero(t, digest.Totals.Other)
	assert.Contains(t, digest.actionsFor("worker", issue.ShortID), "assigned:worker")
	assert.Contains(t, digest.actionsFor("system", issue.ShortID), "unassigned")
}

// actionsFor returns the action sequence the digest recorded for actor on
// issueShortID, or nil when no entry exists for that pair.
func (d *digestBody) actionsFor(actor, issueShortID string) []string {
	for _, a := range d.Actors {
		if a.Actor != actor {
			continue
		}
		for _, iss := range a.Issues {
			if iss.IssueShortID == issueShortID {
				return iss.Actions
			}
		}
	}
	return nil
}

// shortIDOf returns the short_id of an issue given its row id, used to
// translate fixture-time row IDs into the short_id keyed digest output.
func shortIDOf(t *testing.T, env *testenv.Env, issueID int64) string {
	t.Helper()
	iss, err := env.DB.IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	return iss.ShortID
}

// projectDigestPath builds the per-project digest URL with optional
// since/until/actor filters. Empty values are omitted.
func projectDigestPath(projectID int64, since, until, actor string) string {
	q := url.Values{}
	if since != "" {
		q.Set("since", since)
	}
	if until != "" {
		q.Set("until", until)
	}
	if actor != "" {
		q.Set("actor", actor)
	}
	path := daemontest.ProjectPath(projectID) + "/digest"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	return path
}

// fetchDigest GETs the per-project digest with the supplied since/until window
// and returns the decoded body.
func fetchDigest(t *testing.T, env *testenv.Env, projectID int64, since, until string) digestBody {
	t.Helper()
	var out digestBody
	daemontest.EnvGetJSON(t, env, projectDigestPath(projectID, since, until, ""), &out)
	return out
}

// TestDigest_AggregatesByActor exercises the end-to-end digest path: two
// actors create, comment, label, close, and explicitly unblock issues; the
// digest then surfaces per-actor totals and per-issue action sequences.
func TestDigest_AggregatesByActor(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")

	// Alice creates two issues, comments on the first twice, closes it.
	a := daemontest.CreateIssueAs(t, env, pid, "alice", "first")
	_ = daemontest.CreateIssueAs(t, env, pid, "alice", "second")
	daemontest.PostCommentAs(t, env, pid, a, "alice", "looking now")
	daemontest.PostCommentAs(t, env, pid, a, "alice", "found a repro")
	daemontest.CloseIssueAs(t, env, pid, a, "alice", "done")

	// Bob creates an issue, labels it, then bob blocks-his-own-issue with
	// alice's first issue, then unblocks (the unlink credits bob with
	// "unblocks").
	b := daemontest.CreateIssueAs(t, env, pid, "bob", "third")
	daemontest.PostLabelAs(t, env, pid, b, "bob", "bug")
	daemontest.PostLinkAs(t, env, pid, a, "bob", "blocks", b) // a blocks b
	daemontest.DeleteLinkBlocksAs(t, env, pid, a, "bob", b)   // bob unblocks b

	body := fetchDigest(t, env, pid, daemontest.Rfc3339Offset(-time.Hour), daemontest.Rfc3339Offset(time.Hour))

	assert.Equal(t, pid, body.ProjectID)
	assert.GreaterOrEqual(t, body.EventCount, 9)
	assert.Equal(t, 3, body.Totals.Created)
	assert.Equal(t, 1, body.Totals.Closed)
	assert.Equal(t, 2, body.Totals.Commented)
	assert.Equal(t, 1, body.Totals.Labeled)
	assert.Equal(t, 1, body.Totals.Linked)
	assert.Equal(t, 1, body.Totals.Unlinked)
	assert.Equal(t, 1, body.Totals.Unblocked, "unlink of type=blocks should bump unblocked")

	// Actors are sorted alphabetically.
	require.Len(t, body.Actors, 2)
	assert.Equal(t, "alice", body.Actors[0].Actor)
	assert.Equal(t, "bob", body.Actors[1].Actor)
	assert.Equal(t, 2, body.Actors[0].Totals.Created)
	assert.Equal(t, 1, body.Actors[0].Totals.Closed)
	assert.Equal(t, 2, body.Actors[0].Totals.Commented)
	assert.Equal(t, 1, body.Actors[1].Totals.Unblocked)

	// Alice's first issue should show created → commented:2 → closed:done in
	// that canonical order.
	aliceFirst := body.actionsFor("alice", shortIDOf(t, env, a))
	require.NotNil(t, aliceFirst)
	assert.Equal(t, []string{"created", "commented:2", "closed:done"}, aliceFirst)

	// Bob's actions on issue b should include the labeled token and the
	// unblocks-credit referencing issue b.
	bobOnB := body.actionsFor("bob", shortIDOf(t, env, b))
	require.NotNil(t, bobOnB)
	assert.Contains(t, bobOnB, "labeled:bug")
}

// TestDigest_ActorFilter only returns events for the named actors.
func TestDigest_ActorFilter(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")
	_ = daemontest.CreateIssueAs(t, env, pid, "alice", "x")
	_ = daemontest.CreateIssueAs(t, env, pid, "bob", "y")

	var body digestBody
	daemontest.EnvGetJSON(t, env, projectDigestPath(pid, daemontest.Rfc3339Offset(-time.Hour), "", "alice"), &body)
	require.Len(t, body.Actors, 1)
	assert.Equal(t, "alice", body.Actors[0].Actor)
}

func TestDigest_RepeatedActorFiltersIncludeEveryActor(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")
	daemontest.CreateIssueAs(t, env, pid, "alice", "alice issue")
	daemontest.CreateIssueAs(t, env, pid, "bob", "bob issue")
	daemontest.CreateIssueAs(t, env, pid, "carol", "carol issue")

	q := url.Values{}
	q.Set("since", daemontest.Rfc3339Offset(-time.Hour))
	q.Add("actor", "alice")
	q.Add("actor", "bob")
	var body digestBody
	daemontest.EnvGetJSON(t, env, daemontest.ProjectPath(pid)+"/digest?"+q.Encode(), &body)

	require.Len(t, body.Actors, 2)
	assert.Equal(t, "alice", body.Actors[0].Actor)
	assert.Equal(t, "bob", body.Actors[1].Actor)
}

// TestDigest_CountsCreateTimeLabelsOwnerLinks ensures that initial labels,
// owner, and links supplied at issue creation are folded into digest totals
// and per-issue actions. CreateIssue does not emit separate
// issue.labeled/assigned/linked events for create-time state — without payload
// mining the digest would silently undercount common `kata create --label
// bug --owner alice --blocks 7` activity.
func TestDigest_CountsCreateTimeLabelsOwnerLinks(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")

	// Seed a target issue alice's later issue can block.
	target := daemontest.CreateIssueAs(t, env, pid, "alice", "target")
	targetShortID := shortIDOf(t, env, target)

	// Alice creates a richer issue with a label, an owner, and a blocks link.
	var created struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}
	daemontest.EnvPostJSON(t, env, daemontest.ProjectPath(pid)+"/issues", map[string]any{
		"actor":  "alice",
		"title":  "rich",
		"labels": []string{"bug"},
		"owner":  "bob",
		"links": []map[string]any{
			{"type": "blocks", "to_ref": targetShortID},
		},
	}, &created)
	richShortID := created.Issue.ShortID

	digest := fetchDigest(t, env, pid, daemontest.Rfc3339Offset(-time.Hour), daemontest.Rfc3339Offset(time.Hour))

	// Two issues created total. The richer one bumps labeled / assigned /
	// linked even though no separate events were emitted for them.
	assert.Equal(t, 2, digest.Totals.Created)
	assert.Equal(t, 1, digest.Totals.Labeled, "create-time label must fold into digest totals")
	assert.Equal(t, 1, digest.Totals.Assigned, "create-time owner must fold into digest totals")
	assert.Equal(t, 1, digest.Totals.Linked, "create-time link must fold into digest totals")

	require.Len(t, digest.Actors, 1)
	assert.Equal(t, "alice", digest.Actors[0].Actor)
	assert.Equal(t, 1, digest.Actors[0].Totals.Labeled)
	assert.Equal(t, 1, digest.Actors[0].Totals.Assigned)
	assert.Equal(t, 1, digest.Actors[0].Totals.Linked)

	actions := digest.actionsFor("alice", richShortID)
	require.NotNil(t, actions, "rich issue not present in alice's per-issue digest")
	assert.Contains(t, actions, "created")
	assert.Contains(t, actions, "labeled:bug")
	assert.Contains(t, actions, "assigned:bob")
	assert.Contains(t, actions, "blocks:"+targetShortID)
}

// TestDigest_CreateTimeBlockedByEmitsBlockedByAction pins the digest's
// translation of a `--blocked-by N` create-time link. Per kata#1, this
// is stored as type="blocks" with incoming=true; the digest must flip
// the per-issue action token to `blocked_by:<short_id>` so the summary
// reads in the issue's POV. Without the flip, agents see the dependency
// reversed.
func TestDigest_CreateTimeBlockedByEmitsBlockedByAction(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")

	blocker := daemontest.CreateIssueAs(t, env, pid, "alice", "blocker")
	blockerShortID := shortIDOf(t, env, blocker)

	var created struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}
	daemontest.EnvPostJSON(t, env, daemontest.ProjectPath(pid)+"/issues", map[string]any{
		"actor": "alice",
		"title": "blocked-thing",
		"links": []map[string]any{
			{"type": "blocks", "to_ref": blockerShortID, "incoming": true},
		},
	}, &created)
	childShortID := created.Issue.ShortID

	digest := fetchDigest(t, env, pid, daemontest.Rfc3339Offset(-time.Hour), daemontest.Rfc3339Offset(time.Hour))
	actions := digest.actionsFor("alice", childShortID)
	require.NotNil(t, actions, "child not present in alice's per-issue digest")
	assert.Contains(t, actions, "blocked_by:"+blockerShortID,
		"create-time --blocked-by must emit blocked_by:<short_id>, not blocks:<short_id>")
	assert.NotContains(t, actions, "blocks:"+blockerShortID,
		"outgoing-direction action must NOT appear for an incoming link")
}

// TestDigest_BlockedByRemovedIsPlainUnlink pins the digest's actor
// semantics for `kata edit X --remove-blocked-by Y`. From X's POV, X is
// not actively unblocking anyone — X is becoming unblocked. The digest
// must record a plain unlink (Unlinked total + per-issue Unlinked
// action) without crediting X with UnblocksOthers or bumping Unblocked.
// The mirror operation, `kata edit Y --remove-blocks X`, still credits
// Y with unblocking.
func TestDigest_BlockedByRemovedIsPlainUnlink(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")

	blocker := daemontest.CreateIssueAs(t, env, pid, "alice", "blocker")
	child := daemontest.CreateIssueAs(t, env, pid, "alice", "blocked")
	blockerShortID := shortIDOf(t, env, blocker)

	resp, bs := daemontest.EnvDoRaw(t, env, http.MethodPatch, daemontest.IssuePath(pid, child, ""),
		map[string]any{
			"actor":       "alice",
			"links_delta": map[string]any{"add_blocked_by": []string{blockerShortID}},
		}, nil)
	require.Equalf(t, 200, resp.StatusCode, "add: %s", string(bs))
	resp, bs = daemontest.EnvDoRaw(t, env, http.MethodPatch, daemontest.IssuePath(pid, child, ""),
		map[string]any{
			"actor":       "alice",
			"links_delta": map[string]any{"remove_blocked_by": []string{blockerShortID}},
		}, nil)
	require.Equalf(t, 200, resp.StatusCode, "remove: %s", string(bs))

	digest := fetchDigest(t, env, pid, daemontest.Rfc3339Offset(-time.Hour), daemontest.Rfc3339Offset(time.Hour))
	assert.Equal(t, 0, digest.Totals.Unblocked,
		"blocked_by_removed must NOT credit X with unblocking — X was the one being unblocked")
	assert.Equal(t, 1, digest.Totals.Unlinked,
		"blocked_by_removed still records as a plain unlink for digest counts")
}

// TestDigest_PriorityEvents exercises the priority_set / priority_cleared
// digest pipeline end-to-end: counts, totals, and per-issue action tokens.
// The set→clear sequence asserts both new event types are classified by
// applyEvent rather than falling into the Other bucket.
func TestDigest_PriorityEvents(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")
	n := daemontest.CreateIssueAs(t, env, pid, "alice", "p3 issue")

	prio := int64(0)
	resp, _ := postPriority(t, env, pid, n, "alice", &prio)
	require.Equal(t, 200, resp.StatusCode)
	resp, _ = postPriority(t, env, pid, n, "alice", nil) // clear
	require.Equal(t, 200, resp.StatusCode)

	body := fetchDigest(t, env, pid, daemontest.Rfc3339Offset(-time.Hour), daemontest.Rfc3339Offset(time.Hour))
	assert.Equal(t, 1, body.Totals.PrioritySet, "priority_set total")
	assert.Equal(t, 1, body.Totals.PriorityCleared, "priority_cleared total")

	actions := body.actionsFor("alice", shortIDOf(t, env, n))
	require.NotNil(t, actions)
	assert.Contains(t, actions, "priority:0", "set token surfaces the new priority")
	assert.Contains(t, actions, "priority_cleared", "clear token is plain")
}

// TestDigest_RejectsBadSince validates the since parameter.
func TestDigest_RejectsBadSince(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")
	resp := daemontest.EnvDoJSON(t, env, "GET", daemontest.ProjectPath(pid)+"/digest?since=not-a-time", nil, nil)
	assert.Equal(t, 400, resp.StatusCode)
}

// TestDigest_GlobalEndpoint covers the cross-project route.
func TestDigest_GlobalEndpoint(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "kata")
	_ = daemontest.CreateIssueAs(t, env, pid, "alice", "x")

	var body struct {
		ProjectID int64 `json:"project_id"`
		Totals    struct {
			Created int `json:"created"`
		} `json:"totals"`
	}
	daemontest.EnvGetJSON(t, env, "/api/v1/digest?since="+url.QueryEscape(daemontest.Rfc3339Offset(-time.Hour)), &body)
	assert.Equal(t, int64(0), body.ProjectID, "global digest reports project_id=0")
	assert.GreaterOrEqual(t, body.Totals.Created, 1)
}

func TestDigestUsesCurrentProjectName(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.InitLocalWorkspace(t, env, "shop")
	_ = daemontest.CreateIssueAs(t, env, pid, "alice", "before the rename")
	_, err := env.DB.RenameProject(t.Context(), pid, "store")
	require.NoError(t, err)
	_ = daemontest.CreateIssueAs(t, env, pid, "alice", "after the rename")

	for _, path := range []string{"/api/v1/digest", daemontest.ProjectPath(pid) + "/digest"} {
		var body struct {
			Actors []struct {
				Issues []struct {
					ProjectName string `json:"project_name"`
				} `json:"issues"`
			} `json:"actors"`
		}
		daemontest.EnvGetJSON(t, env, path+"?since="+url.QueryEscape(daemontest.Rfc3339Offset(-time.Hour)), &body)
		require.Len(t, body.Actors, 1, path)
		require.Len(t, body.Actors[0].Issues, 2, path)
		for _, issue := range body.Actors[0].Issues {
			assert.Equal(t, "store", issue.ProjectName, path)
		}
	}
}
