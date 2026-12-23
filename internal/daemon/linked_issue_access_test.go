package daemon_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

// linkedReadStore runs a hook once after the daemon's batch read of
// relationships, linked issues or children.
type linkedReadStore struct {
	db.Storage
	afterRelationships, afterPeers, afterChildren func()
}

func (s *linkedReadStore) RelationshipsByIssues(ctx context.Context, ids []int64) (map[int64]db.IssueRelationships, error) {
	relationships, err := s.Storage.RelationshipsByIssues(ctx, ids)
	if hook := s.afterRelationships; hook != nil {
		s.afterRelationships = nil
		hook()
	}
	return relationships, err
}

func (s *linkedReadStore) LinkedIssuesByIDs(ctx context.Context, ids []int64) (map[int64]db.LinkedIssue, error) {
	issues, err := s.Storage.LinkedIssuesByIDs(ctx, ids)
	if hook := s.afterPeers; hook != nil {
		s.afterPeers = nil
		hook()
	}
	return issues, err
}

func (s *linkedReadStore) LinkedChildrenByIssues(ctx context.Context, ids []int64) (map[int64][]db.LinkedIssue, error) {
	children, err := s.Storage.LinkedChildrenByIssues(ctx, ids)
	if hook := s.afterChildren; hook != nil {
		s.afterChildren = nil
		hook()
	}
	return children, err
}

func linkedIssuePaths(f projectAccessFixture) []string {
	return []string{
		"/api/v1/issues", "/api/v1/ready",
		fmt.Sprintf("/api/v1/projects/%d/issues", f.public.ID), fmt.Sprintf("/api/v1/projects/%d/ready", f.public.ID),
	}
}

// listedLinkedUIDs returns the linked issues that each listed issue names,
// keyed by the listed issue's UID and the kind of link.
func listedLinkedUIDs(t *testing.T, body []byte) map[string][]string {
	t.Helper()
	var listed struct {
		Issues []struct {
			UID     string         `json:"uid"`
			Parent  *api.LinkPeer  `json:"parent"`
			Blocks  []api.LinkPeer `json:"blocks"`
			Related []api.LinkPeer `json:"related"`
		} `json:"issues"`
	}
	require.NoError(t, json.Unmarshal(body, &listed))
	linked := map[string][]string{}
	for _, issue := range listed.Issues {
		linked[issue.UID+" parent"] = []string{}
		if issue.Parent != nil {
			linked[issue.UID+" parent"] = []string{issue.Parent.UID}
		}
		for _, peer := range issue.Blocks {
			linked[issue.UID+" blocked"] = append(linked[issue.UID+" blocked"], peer.UID)
		}
		for _, peer := range issue.Related {
			linked[issue.UID+" related"] = append(linked[issue.UID+" related"], peer.UID)
		}
	}
	return linked
}

func TestProjectAccessListsShowOnlyVisibleLinkedIssues(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := newProjectAccessFixture(t, store)
		peers := map[string]db.Issue{}
		for _, project := range []db.Project{f.public, f.private} {
			for _, kind := range []string{"parent", "child", "blocked", "related"} {
				peers[project.Name+" "+kind] = createChildLinkIssue(t.Context(), t, store, project.ID, kind)
			}
		}
		link := func(from, to db.Issue, kind string) {
			_, err := store.CreateLink(t.Context(), db.CreateLinkParams{FromIssueID: from.ID, ToIssueID: to.ID, Type: kind, Author: "admin"})
			require.NoError(t, err)
		}
		hiddenChild := createChildLinkIssue(t.Context(), t, store, f.public.ID, "visible child of a hidden parent")
		link(f.visible, peers[f.public.Name+" parent"], "parent")
		link(hiddenChild, peers[f.private.Name+" parent"], "parent")
		for _, project := range []db.Project{f.public, f.private} {
			link(peers[project.Name+" child"], f.visible, "parent")
			link(f.visible, peers[project.Name+" blocked"], "blocks")
			link(f.visible, peers[project.Name+" related"], "related")
		}

		for _, path := range linkedIssuePaths(f) {
			t.Run(path, func(t *testing.T) {
				for actor, want := range map[string]struct {
					projects []db.Project
					counts   db.ChildCounts
				}{
					"member":    {[]db.Project{f.public, f.private}, db.ChildCounts{Open: 2, Total: 2}},
					"nonmember": {[]db.Project{f.public}, db.ChildCounts{Open: 1, Total: 1}},
				} {
					status, _, body := f.request(t, http.MethodGet, path, actor, nil, nil)
					require.Equal(t, http.StatusOK, status, string(body))
					assert.Equal(t, want.counts, listedChildCounts(t, body, f.visible.UID), actor)
					uids := func(kind string) []string {
						var out []string
						for _, project := range want.projects {
							out = append(out, peers[project.Name+" "+kind].UID)
						}
						return out
					}
					linked := listedLinkedUIDs(t, body)
					assert.Equal(t, []string{peers[f.public.Name+" parent"].UID}, linked[f.visible.UID+" parent"], "%s: parent", actor)
					assert.ElementsMatch(t, uids("blocked"), linked[f.visible.UID+" blocked"], "%s: blocked", actor)
					assert.ElementsMatch(t, uids("related"), linked[f.visible.UID+" related"], "%s: related", actor)
					// The first project is the public one, and this parent is private.
					assert.Equal(t, uids("parent")[1:], linked[hiddenChild.UID+" parent"], "%s: restricted parent", actor)
					if actor == "nonmember" {
						for _, kind := range []string{"parent", "child", "blocked", "related"} {
							assert.NotContains(t, string(body), peers[f.private.Name+" "+kind].UID, "nonmember must not see the restricted %s", kind)
						}
					}
				}
			})
		}
	})
}

// A list names its linked issues and counts its children, so it is withheld
// when one of them leaves the caller's projects before the response is sent.
func TestProjectAccessWithholdsListWhenLinkedIssueMoves(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := newProjectAccessFixture(t, store)
		spoke, err := store.CreateProject(t.Context(), "spoke-project")
		require.NoError(t, err)
		for _, path := range linkedIssuePaths(f) {
			for _, kind := range []string{"parent", "related"} {
				t.Run(kind+path, func(t *testing.T) {
					linked := createChildLinkIssue(t.Context(), t, store, spoke.ID, "Linked issue")
					// The linked issue is a child of the listed issue, or its peer.
					// It is closed so that no list returns it as a row.
					from, to := linked, f.visible
					if kind == "related" {
						from, to = f.visible, linked
					}
					_, err := store.CreateLink(t.Context(), db.CreateLinkParams{FromIssueID: from.ID, ToIssueID: to.ID, Type: kind, Author: "admin"})
					require.NoError(t, err)
					_, _, _, err = store.CloseIssue(t.Context(), linked.ID, "done", "admin", "", nil)
					require.NoError(t, err)
					linked, err = store.IssueByID(t.Context(), linked.ID)
					require.NoError(t, err)
					move := func() {
						_, moveErr := store.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
							IssueID: linked.ID, FromProjectID: spoke.ID, ToProjectID: f.private.ID,
							IfMatchRev: linked.Revision, Actor: "admin",
						})
						require.NoError(t, moveErr)
					}
					wrapped := &linkedReadStore{Storage: store, afterChildren: move}
					if kind == "related" {
						wrapped = &linkedReadStore{Storage: store, afterPeers: move}
					}
					raced := projectAccessFixtureWithStorage(t, f, wrapped)
					status, _, body := raced.request(t, http.MethodGet, path+"?status=open", "nonmember", nil, nil)
					assert.Equal(t, http.StatusNotFound, status, string(body))
					status, _, body = raced.request(t, http.MethodGet, path, "nonmember", nil, nil)
					assert.Equal(t, http.StatusOK, status, string(body))
				})
			}
		}
	})
}

// The relationships already hold a child count when the children are read. A
// child that moves between the two reads must not stay in the count.
func TestProjectAccessListDropsChildThatMovedAfterItWasCounted(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := newProjectAccessFixture(t, store)
		spoke, err := store.CreateProject(t.Context(), "spoke-project")
		require.NoError(t, err)
		staying := createChildLinkIssue(t.Context(), t, store, f.public.ID, "Staying child")
		moving := createChildLinkIssue(t.Context(), t, store, spoke.ID, "Moving child")
		for _, child := range []db.Issue{staying, moving} {
			_, err = store.CreateLink(t.Context(), db.CreateLinkParams{FromIssueID: child.ID, ToIssueID: f.visible.ID, Type: "parent", Author: "admin"})
			require.NoError(t, err)
		}
		// It is closed so that the list does not return it as a row.
		_, _, _, err = store.CloseIssue(t.Context(), moving.ID, "done", "admin", "", nil)
		require.NoError(t, err)
		moving, err = store.IssueByID(t.Context(), moving.ID)
		require.NoError(t, err)
		raced := projectAccessFixtureWithStorage(t, f, &linkedReadStore{Storage: store, afterRelationships: func() {
			_, moveErr := store.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
				IssueID: moving.ID, FromProjectID: spoke.ID, ToProjectID: f.private.ID,
				IfMatchRev: moving.Revision, Actor: "admin",
			})
			require.NoError(t, moveErr)
		}})
		status, _, body := raced.request(t, http.MethodGet, "/api/v1/issues?status=open", "nonmember", nil, nil)
		require.Equal(t, http.StatusOK, status, string(body))
		assert.Equal(t, db.ChildCounts{Open: 1, Total: 1}, listedChildCounts(t, body, f.visible.UID))
	})
}
