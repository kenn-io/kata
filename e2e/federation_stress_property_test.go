//go:build federation_stress && ((linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64))

package e2e_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

func TestFederationStressRandomizedWorkload(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		runFederationStressCase(ht, func(t *federationStressCase) {
			fx := newFederationStressFixture(t, 3)
			fx.enableProject(t, "stress")
			steps := hegel.Draw(t, hegel.Integers(6, 12))
			for range steps {
				fx.applyRandomOperation(t)
				fx.waitForConvergence(t)
				fx.assertNoDuplicateLiveClaims(t)
			}
			fx.waitForConvergence(t)
			fx.assertNoDuplicateLiveClaims(t)
		})
	})
}

// federationStressCase gives each generated workload its own lifetime.
// hegel.T takes Context and Cleanup from the enclosing test, so without this
// the daemons of every workload would run until the whole test ends.
type federationStressCase struct {
	*hegel.T
	ctx      context.Context
	cleanups []func()
	failed   bool
}

func runFederationStressCase(ht *hegel.T, body func(*federationStressCase)) {
	ctx, cancel := context.WithCancel(ht.Context())
	c := &federationStressCase{T: ht, ctx: ctx, failed: true}
	// A failed check unwinds the body, so cleanup has to be deferred.
	defer func() {
		cancel()
		for i := len(c.cleanups) - 1; i >= 0; i-- {
			c.cleanups[i]()
		}
	}()
	body(c)
	c.failed = false
}

func (c *federationStressCase) Context() context.Context { return c.ctx }
func (c *federationStressCase) Cleanup(fn func())        { c.cleanups = append(c.cleanups, fn) }
func (c *federationStressCase) Failed() bool             { return c.failed }

func (fx *federationStressFixture) applyRandomOperation(t *federationStressCase) {
	t.Helper()
	fx.opSeq++
	switch hegel.Draw(t, hegel.Integers(0, 5)) {
	case 0:
		fx.createIssueOnNode(t, fx.hub, "hub-create")
	case 1:
		if spoke, ok := fx.drawRunningSpoke(t); ok {
			fx.createIssueOnNode(t, spoke, "spoke-create")
		}
	case 2:
		fx.acquireSpokeHardClaim(t)
	case 3:
		fx.releaseSpokeClaim(t)
	case 4:
		fx.editClaimedIssue(t)
	case 5:
		fx.commentClaimedIssue(t)
	}
}

func (fx *federationStressFixture) acquireSpokeHardClaim(t *federationStressCase) {
	t.Helper()
	spoke, issue, ok := fx.drawSpokeLiveIssue(t)
	if !ok {
		return
	}
	actor := fx.drawActor(t)
	_ = fx.acquireClaim(t, spoke, issue.ShortID, actor)
}

func (fx *federationStressFixture) releaseSpokeClaim(t *federationStressCase) {
	t.Helper()
	spoke, ok := fx.drawRunningSpoke(t)
	if !ok {
		return
	}
	claim, ok := fx.drawLiveClaim(t, spoke)
	if !ok {
		return
	}
	fx.postClaimAction(t, spoke, claim.IssueRef, "release", map[string]any{
		"holder": claim.Holder,
		"reason": "stress release",
	})
}

func (fx *federationStressFixture) editClaimedIssue(t *federationStressCase) {
	t.Helper()
	spoke, issue, ok := fx.drawSpokeLiveIssue(t)
	if !ok {
		return
	}
	actor := fx.drawActor(t)
	if !fx.acquireClaim(t, spoke, issue.ShortID, actor) {
		return
	}
	switch hegel.Draw(t, hegel.Integers(0, 3)) {
	case 0:
		fx.patchIssue(t, spoke, issue.ShortID, map[string]any{
			"actor": actor,
			"title": fmt.Sprintf("stress title %03d", fx.opSeq),
			"body":  fmt.Sprintf("stress body %03d", fx.opSeq),
		})
	case 1:
		priority := int64(hegel.Draw(t, hegel.Integers(0, 3)))
		fx.patchIssue(t, spoke, issue.ShortID, map[string]any{
			"actor":        actor,
			"set_priority": priority,
		})
	case 2:
		fx.patchIssue(t, spoke, issue.ShortID, map[string]any{
			"actor":          actor,
			"clear_priority": true,
		})
	case 3:
		fx.addLabel(t, spoke, issue.ShortID, actor,
			fmt.Sprintf("stress:%d", hegel.Draw(t, hegel.Integers(0, 5))))
	}
}

func (fx *federationStressFixture) commentClaimedIssue(t *federationStressCase) {
	t.Helper()
	actor := fx.drawActor(t)
	if hegel.Draw(t, hegel.Booleans()) {
		issue, ok := fx.drawIssue(t, fx.hub, false)
		if !ok {
			return
		}
		if !fx.acquireClaim(t, fx.hub, issue.ShortID, actor) {
			return
		}
		fx.commentOnNode(t, fx.hub, issue.ShortID, actor)
		return
	}
	spoke, issue, ok := fx.drawSpokeLiveIssue(t)
	if !ok {
		return
	}
	if !fx.acquireClaim(t, spoke, issue.ShortID, actor) {
		return
	}
	fx.commentOnNode(t, spoke, issue.ShortID, actor)
}

func (fx *federationStressFixture) drawActor(t *federationStressCase) string {
	t.Helper()
	actors := []string{"alice", "bob", "charlie", "dana"}
	return hegel.Draw(t, hegel.SampledFrom(actors))
}

func (fx *federationStressFixture) drawRunningSpoke(t *federationStressCase) (*federationStressNode, bool) {
	t.Helper()
	var running []*federationStressNode
	for _, spoke := range fx.spokes {
		if spoke.running {
			running = append(running, spoke)
		}
	}
	if len(running) == 0 {
		return nil, false
	}
	// Draw an index: a failure report prints drawn values, and a node is large.
	return running[hegel.Draw(t, hegel.Integers(0, len(running)-1))], true
}

func (fx *federationStressFixture) drawSpokeLiveIssue(t *federationStressCase) (*federationStressNode, federationStressIssue, bool) {
	t.Helper()
	spoke, ok := fx.drawRunningSpoke(t)
	if !ok {
		return nil, federationStressIssue{}, false
	}
	issues := fx.issuesOnNode(t, spoke, false)
	hubKnown := issues[:0]
	for _, issue := range issues {
		if fx.issueLiveOnHub(t, issue.UID) {
			hubKnown = append(hubKnown, issue)
		}
	}
	if len(hubKnown) == 0 {
		return nil, federationStressIssue{}, false
	}
	issue := hegel.Draw(t, hegel.SampledFrom(hubKnown))
	return spoke, issue, true
}

func (fx *federationStressFixture) drawIssue(
	t *federationStressCase,
	node *federationStressNode,
	includeDeleted bool,
) (federationStressIssue, bool) {
	t.Helper()
	issues := fx.issuesOnNode(t, node, includeDeleted)
	if len(issues) == 0 {
		return federationStressIssue{}, false
	}
	return hegel.Draw(t, hegel.SampledFrom(issues)), true
}

type federationStressLiveClaim struct {
	IssueRef string
	Holder   string
}

func (fx *federationStressFixture) drawLiveClaim(
	t *federationStressCase,
	node *federationStressNode,
) (federationStressLiveClaim, bool) {
	t.Helper()
	rows, err := node.db.QueryContext(t.Context(), `
		SELECT i.short_id, c.holder
		  FROM issue_claims c
		  JOIN issues i ON i.uid = c.issue_uid
		 WHERE c.project_id = ?
		   AND c.released_at IS NULL
		   AND i.deleted_at IS NULL
		 ORDER BY c.id`, node.projectID)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var claims []federationStressLiveClaim
	for rows.Next() {
		var claim federationStressLiveClaim
		require.NoError(t, rows.Scan(&claim.IssueRef, &claim.Holder))
		claims = append(claims, claim)
	}
	require.NoError(t, rows.Err())
	if len(claims) == 0 {
		return federationStressLiveClaim{}, false
	}
	return hegel.Draw(t, hegel.SampledFrom(claims)), true
}
