package federation_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
)

func directNextSpoke(t *testing.T, root *relayMatrixNode, setup func(*daemon.ServerConfig)) *relayMatrixNode {
	t.Helper()
	node := newRelayMatrixNode(t, "sqlite", "local-member")
	enrollLegacyRelaySpoke(t, root, node)
	cfg := daemon.ServerConfig{DB: node.store, FederationCredentials: node.credentials, RootSigning: daemon.NewRootSigning(node.signer), Auth: config.AuthConfig{Token: "bootstrap-test-token", RequireTokenIdentity: true},
		FederationPushPending: federation.DirectSpokePushPending(node.store, nil, node.credentials),
		FederationPullOnce: func(ctx context.Context, b db.FederationBinding, c config.FederationCredential) error {
			return federation.SyncFederationPullOnlyOnce(ctx, node.store, b, c, node.credentials)
		},
	}
	if setup != nil {
		setup(&cfg)
	}
	srv := daemon.NewServer(cfg)
	t.Cleanup(func() { require.NoError(t, srv.Close()) })
	h := srv.Handler()
	node.handler.Store(&h)
	return node
}

func requestNext(t *testing.T, n *relayMatrixNode, key string, status int) []byte {
	t.Helper()
	return requestNextBody(t, n, key, status, `{"ttl_seconds":300,"actor":"spoof"}`)
}

func requestNextBody(t *testing.T, n *relayMatrixNode, key string, status int, body string) []byte {
	t.Helper()
	endpoint := fmt.Sprintf("%s/api/v1/projects/%d/ready/actions/claim", n.http.URL, n.project.ID)
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, strings.NewReader(body))
	require.NoError(t, err)
	r.Header.Set("Authorization", "Bearer "+n.userToken)
	r.Header.Set("Idempotency-Key", key)
	r.Header.Set("Content-Type", "application/json")
	res, err := n.http.Client().Do(r)
	require.NoError(t, err)
	raw, err := io.ReadAll(res.Body)
	require.NoError(t, res.Body.Close())
	require.NoError(t, err)
	require.Equal(t, status, res.StatusCode, string(raw))
	return raw
}

func nextHit(t *testing.T, n *relayMatrixNode, changed bool) string {
	t.Helper()
	return nextHitWithKey(t, n, "shared", changed)
}

func nextHitWithKey(t *testing.T, n *relayMatrixNode, key string, changed bool) string {
	t.Helper()
	raw := requestNext(t, n, key, 200)
	var out api.ClaimNextReadyIssueResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Equal(t, changed, out.Changed, string(raw))
	require.True(t, out.Held)
	require.Empty(t, out.Events)
	require.Nil(t, out.Event)
	require.Nil(t, out.Assignment)
	require.NotNil(t, out.Issue)
	require.NotEmpty(t, out.Issue.Title)
	require.Equal(t, n.project.ID, out.Issue.ProjectID)
	require.Equal(t, &n.credential.Actor, out.Issue.Owner)
	require.NotNil(t, out.Issue.AssignmentExpiresOn)
	return out.Issue.UID
}

func TestForwardNextRace(t *testing.T) {
	root, _, _, first := newRelayClaimChain(t)
	second, _, err := root.store.CreateIssue(db.WithRootAttribution(t.Context(), root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Title: "another", Author: root.account})
	require.NoError(t, err)
	// Both start without either create event, using the same actor but independent keys.
	nodes := []*relayMatrixNode{directNextSpoke(t, root, nil), directNextSpoke(t, root, nil)}
	results := make([]string, len(nodes))
	var wg sync.WaitGroup
	for i, node := range nodes {
		wg.Go(func() { results[i] = nextHitWithKey(t, node, node.store.InstanceUID(), true) })
	}
	wg.Wait()
	require.ElementsMatch(t, []string{first.UID, second.UID}, results)
	for i, node := range nodes {
		require.Equal(t, results[i], nextHitWithKey(t, node, node.store.InstanceUID(), false))
	}
}

func TestForwardNextDelayedRelease(t *testing.T) {
	root, _, _, issue := newRelayClaimChain(t)
	ctx := db.WithRootAttribution(t.Context(), root.signer, root.account)
	_, _, _, err := root.store.UpdateOwner(ctx, issue.ID, &root.account, root.account)
	require.NoError(t, err)
	offline := directNextSpoke(t, root, nil)
	syncRelayMatrixNode(t, offline)
	local, err := offline.store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, release, _, err := offline.store.UpdateOwner(t.Context(), local.ID, nil, root.account)
	require.NoError(t, err)
	require.NotNil(t, release)
	_, _, _, err = root.store.UpdateOwner(ctx, issue.ID, nil, root.account)
	require.NoError(t, err)
	n := directNextSpoke(t, root, nil)
	require.Equal(t, issue.UID, nextHit(t, n, true))
	// The offline spoke uploads its older release through the hub's ingest route.
	syncRelayMatrixNode(t, offline)
	uploaded, err := root.store.EventsByUIDs(ctx, root.project.ID, []string{release.UID})
	require.NoError(t, err)
	require.Len(t, uploaded, 1)
	current, err := root.store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.Equal(t, &root.account, current.Owner)
	require.Equal(t, issue.UID, nextHit(t, n, false))
}

func TestForwardNextPurgeReset(t *testing.T) {
	for _, scenario := range []string{"assigned", "renewed before reset", "renewed after reset", "released"} {
		t.Run(scenario, func(t *testing.T) {
			root, relay, _, issue := newRelayClaimChain(t)
			n := directNextSpoke(t, root, nil)
			require.Equal(t, issue.UID, nextHit(t, n, true))
			ctx := db.WithRootAttribution(t.Context(), root.signer, root.account)
			renew := func() {
				t.Helper()
				renewed, err := root.store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: issue.ID, Actor: root.account, TTL: time.Hour})
				require.NoError(t, err)
				require.Equal(t, "issue.assignment_renewed", renewed.Event.Type)
			}
			if scenario == "renewed before reset" {
				renew()
			}
			other, _, err := root.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: root.project.ID, Title: "unrelated", Author: root.account})
			require.NoError(t, err)
			syncRelayMatrixNode(t, relay)
			_, err = root.store.PurgeIssue(ctx, other.ID, root.account, nil)
			require.NoError(t, err)
			switch scenario {
			case "renewed after reset":
				syncRelayMatrixNode(t, n)
				renew()
				// Merely seeing the renewal cannot confirm its missing original.
				original := root.handler.Load()
				h := http.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Get("issue_uid") == issue.UID {
						_ = json.MarshalWrite(w, api.PollEventsBody{Events: []api.EventEnvelope{}})
						return
					}
					(*original).ServeHTTP(w, r)
				}))
				root.handler.Store(&h)
				require.Contains(t, string(requestNext(t, n, "shared", 504)), "claim_pending")
				root.handler.Store(original)
			case "released":
				_, _, _, err = root.store.UpdateOwner(ctx, issue.ID, nil, root.account)
				require.NoError(t, err)
				require.Nil(t, replayUnheld(t, n, issue.UID).Owner)
				return
			}
			require.Equal(t, issue.UID, nextHit(t, n, false))
			require.Equal(t, issue.UID, nextHit(t, n, false))
		})
	}
}

func TestForwardNextLostClaim(t *testing.T) {
	root, _, _, issue := newRelayClaimChain(t)
	n := directNextSpoke(t, root, nil)
	require.Equal(t, issue.UID, nextHit(t, n, true))
	ctx := db.WithRootAttribution(t.Context(), root.signer, root.account)
	_, _, _, err := root.store.UpdateOwner(ctx, issue.ID, nil, root.account)
	require.NoError(t, err)
	out := replayUnheld(t, n, issue.UID)
	require.Nil(t, out.Owner)
	current, err := root.store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.Nil(t, current.Owner)
}

func TestForwardNextReclaimedByAnotherSpoke(t *testing.T) {
	for _, loss := range []string{"release", "expiry"} {
		t.Run(loss, func(t *testing.T) {
			root, _, _, issue := newRelayClaimChain(t)
			first := directNextSpoke(t, root, nil)
			second := directNextSpoke(t, root, nil)
			require.Equal(t, first.credential.Actor, second.credential.Actor)
			require.Equal(t, issue.UID, nextHit(t, first, true))
			ctx := db.WithRootAttribution(t.Context(), root.signer, root.account)
			if loss == "release" {
				_, _, _, err := root.store.UpdateOwner(ctx, issue.ID, nil, root.account)
				require.NoError(t, err)
			} else {
				current, err := root.store.IssueByID(ctx, issue.ID)
				require.NoError(t, err)
				require.NotNil(t, current.AssignmentExpiresOn)
				events, err := root.store.ExpireAssignments(ctx, db.ExpireAssignmentsParams{
					ProjectID: root.project.ID, Now: *current.AssignmentExpiresOn,
				})
				require.NoError(t, err)
				require.Len(t, events, 1)
				require.Equal(t, "issue.assignment_expired", events[0].Type)
			}
			replayUnheld(t, first, issue.UID)
			require.Equal(t, issue.UID, nextHitWithKey(t, second, "another", true))
			// The new assignment belongs to the same actor but cannot revive the old receipt.
			replayUnheld(t, first, issue.UID)
			require.Equal(t, issue.UID, nextHitWithKey(t, second, "another", false))
		})
	}
}

func TestForwardNextRenewal(t *testing.T) {
	root, _, _, issue := newRelayClaimChain(t)
	n, advance := nextSpokeWithPartialPull(t, root)
	require.Equal(t, issue.UID, nextHit(t, n, true))
	// A partial pull can reach the original assignment before the renewal.
	// The retry must keep pulling through the new position.
	advance()
	ctx := db.WithRootAttribution(t.Context(), root.signer, root.account)
	renewed, err := root.store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: issue.ID, Actor: root.account, TTL: time.Hour})
	require.NoError(t, err)
	require.Equal(t, "issue.assignment_renewed", renewed.Event.Type)
	require.Equal(t, issue.UID, nextHit(t, n, false))
	local, err := n.store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, renewed.Issue.AssignmentExpiresOn, local.AssignmentExpiresOn)
}

// A release and reclaim can leave both the actor and expiry unchanged.
func replaceNextClaim(ctx context.Context, root *relayMatrixNode, issueID int64) error {
	ctx = db.WithRootAttribution(ctx, root.signer, root.account)
	current, err := root.store.IssueByID(ctx, issueID)
	if err != nil {
		return err
	}
	if current.AssignmentExpiresOn == nil {
		return errors.New("expected a timed claim before pull")
	}
	if _, _, _, err := root.store.UpdateOwner(ctx, issueID, nil, root.account); err != nil {
		return err
	}
	const ttl = 5 * time.Minute
	_, err = root.store.ClaimOwner(ctx, db.ClaimOwnerParams{
		IssueID: issueID, Actor: root.account, TTL: ttl, Now: current.AssignmentExpiresOn.Add(-ttl),
	})
	return err
}

func newDirectNextHub(t *testing.T) (*relayMatrixNode, db.Issue) {
	t.Helper()
	root := newRelayMatrixNode(t, "sqlite", "member")
	ctx := t.Context()
	project, err := root.store.CreateProject(ctx, "source")
	require.NoError(t, err)
	root.project = project
	_, err = root.store.EnableProjectFederation(ctx, project.ID, root.account)
	require.NoError(t, err)
	issue, _, err := root.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "first", Author: root.account})
	require.NoError(t, err)
	return root, issue
}

func TestForwardNextReclaimedDuringPull(t *testing.T) {
	for _, tc := range []struct {
		name  string
		turn  int
		reset bool
	}{
		{"pull-1", 1, false},
		{"pull-2", 2, false},
		{"pull-2-reset", 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, issue := newDirectNextHub(t)
			hubCtx := t.Context()
			n := directNextSpoke(t, root, func(cfg *daemon.ServerConfig) {
				pull := cfg.FederationPullOnce
				calls := 0
				cfg.FederationPullOnce = func(ctx context.Context, b db.FederationBinding, c config.FederationCredential) error {
					calls++
					if calls == tc.turn {
						if err := replaceNextClaim(ctx, root, issue.ID); err != nil {
							return err
						}
						if tc.reset {
							other, _, err := root.store.CreateIssue(hubCtx, db.CreateIssueParams{ProjectID: root.project.ID, Title: "unrelated", Author: root.account})
							if err != nil {
								return err
							}
							if _, err := root.store.PurgeIssue(hubCtx, other.ID, root.account, nil); err != nil {
								return err
							}
						}
					}
					return pull(ctx, b, c)
				}
			})
			if tc.turn == 2 {
				require.Equal(t, issue.UID, nextHit(t, n, true))
			}
			var out api.ClaimNextReadyIssueResponseBody
			require.NoError(t, json.Unmarshal(requestNext(t, n, "shared", 200), &out))
			require.Equal(t, tc.turn == 1, out.Changed)
			require.NotNil(t, out.Issue)
			require.Equal(t, issue.UID, out.Issue.UID)
			require.Equal(t, &root.account, out.Issue.Owner)
			require.NotNil(t, out.Issue.AssignmentExpiresOn)
			require.False(t, out.Held)
		})
	}
}

// Catch-up can see a close that happened after the hub checked the receipt.
func TestForwardNextClosedDuringReplay(t *testing.T) {
	root, _, _, issue := newRelayClaimChain(t)
	n := directNextSpoke(t, root, func(cfg *daemon.ServerConfig) {
		pull := cfg.FederationPullOnce
		turn := 0
		cfg.FederationPullOnce = func(ctx context.Context, b db.FederationBinding, c config.FederationCredential) error {
			turn++
			if turn == 2 {
				hubCtx := db.WithRootAttribution(t.Context(), root.signer, root.account)
				if _, _, _, err := root.store.CloseIssue(hubCtx, issue.ID, "done", root.account, "", nil); err != nil {
					return err
				}
			}
			return pull(ctx, b, c)
		}
	})
	require.Equal(t, issue.UID, nextHit(t, n, true))
	// Owner or expiry no longer matches the hub snapshot. Retry to confirm.
	require.Contains(t, string(requestNext(t, n, "shared", 504)), "claim_pending")
	require.Equal(t, "closed", replayUnheld(t, n, issue.UID).Status)
}

// Import a provider close and reopen without advancing the content version.
// These issue.updated events preserve the owner but end the timed assignment.
func importNextStatusChanges(ctx context.Context, root *relayMatrixNode, issue db.Issue) error {
	ctx = db.WithRootAttribution(ctx, root.signer, root.account)
	mapping, err := root.store.UpsertImportMapping(ctx, db.ImportMappingParams{
		ProjectID: root.project.ID, Source: "ticktick:example", ObjectType: "issue", ExternalID: "task:example", IssueID: &issue.ID,
	})
	if err != nil {
		return err
	}
	at := time.Now().UTC()
	for i, status := range []string{"closed", "open"} {
		item := db.ImportItem{
			ExternalID: mapping.ExternalID, Author: issue.Author, Title: issue.Title,
			CreatedAt: issue.CreatedAt, UpdatedAt: issue.UpdatedAt, Status: status,
		}
		if status == "closed" {
			item.ClosedReason, item.ClosedAt = new("done"), &at
		}
		_, _, err := root.store.ImportBatch(ctx, db.ImportBatchParams{
			ProjectID: root.project.ID, Source: mapping.Source, Actor: root.account, Items: []db.ImportItem{item},
			ImportStatusObservations: map[string]db.IssueStatusObservation{
				item.ExternalID: {Raw: &status, Version: at.Add(time.Duration(i) * time.Second)},
			},
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func TestForwardNextStatusOnlyReplay(t *testing.T) {
	root, _, _, issue := newRelayClaimChain(t)
	var pulls atomic.Int32
	n := directNextSpoke(t, root, func(cfg *daemon.ServerConfig) {
		pull := cfg.FederationPullOnce
		cfg.FederationPullOnce = func(ctx context.Context, b db.FederationBinding, c config.FederationCredential) error {
			if pulls.Add(1) == 2 {
				if err := importNextStatusChanges(ctx, root, issue); err != nil {
					return err
				}
			}
			return pull(ctx, b, c)
		}
	})
	require.Equal(t, issue.UID, nextHit(t, n, true))

	// The pull saw a newer expiry than the hub response.
	require.Contains(t, string(requestNext(t, n, "shared", 504)), "claim_pending")
	local, err := n.store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "open", local.Status)
	require.Equal(t, &n.credential.Actor, local.Owner)
	require.Nil(t, local.AssignmentExpiresOn)

	require.Nil(t, replayUnheld(t, n, issue.UID).AssignmentExpiresOn)
	require.Equal(t, int32(3), pulls.Load())
}

func TestForwardNextRelay(t *testing.T) {
	root, relay, leaf, issue := newRelayClaimChain(t)
	require.Contains(t, string(requestNext(t, leaf, "key", 409)), "federated_claim_next_unsupported")
	require.Equal(t, issue.UID, nextHit(t, relay, true))
	require.Equal(t, issue.UID, nextHit(t, relay, false))
	require.JSONEq(t, `{"issue":null,"changed":false,"held":false,"events":[]}`, string(requestNext(t, relay, "empty", 200)))
	require.NotEqual(t, relay.account, root.account)
	receipts, err := relay.store.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: relay.project.ID, Types: []string{db.NextClaimResolved}, Limit: 1})
	require.NoError(t, err)
	require.Empty(t, receipts)
}

func TestForwardNextDirectCLILease(t *testing.T) {
	root, _, _, issue := newRelayClaimChain(t)
	spoke := directNextSpoke(t, root, nil)
	syncRelayMatrixNode(t, spoke)
	status, acquired := relayClaimAction(t, spoke, issue.UID, "acquire", "cli")
	require.Equal(t, http.StatusOK, status)
	require.True(t, acquired.Granted)
	require.Equal(t, issue.UID, nextHit(t, spoke, true))
}

func TestForwardNextRelayCLILease(t *testing.T) {
	_, relay, _, issue := newRelayClaimChain(t)
	status, acquired := relayClaimAction(t, relay, issue.UID, "acquire", "cli")
	require.Equal(t, http.StatusOK, status)
	require.True(t, acquired.Granted)
	require.Equal(t, issue.UID, nextHit(t, relay, true))
}

type nextHostAccess struct{}

func (nextHostAccess) Authorize(context.Context, daemon.HostAccessRequest) (daemon.HostAccessDecision, error) {
	return daemon.HostAccessDecision{TransactionFence: func(context.Context, db.Transaction) error { return nil }}, nil
}

func TestForwardNextHostLease(t *testing.T) {
	root, _, _, issue := newRelayClaimChain(t)
	spoke := directNextSpoke(t, root, func(cfg *daemon.ServerConfig) {
		cfg.Auth = config.AuthConfig{}
		cfg.HostAccess = nextHostAccess{}
	})
	syncRelayMatrixNode(t, spoke)
	server := *spoke.handler.Load()
	asSubject := func(subject string) {
		var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := daemon.WithPrincipal(r.Context(), daemon.Principal{Kind: daemon.PrincipalHost, Subject: subject, Actor: spoke.account})
			server.ServeHTTP(w, r.WithContext(ctx))
		})
		spoke.handler.Store(&handler)
	}
	asSubject("first")
	status, acquired := relayClaimAction(t, spoke, issue.UID, "acquire", "cli")
	require.Equal(t, http.StatusOK, status)
	require.True(t, acquired.Granted)
	asSubject("second")
	require.JSONEq(t, `{"issue":null,"changed":false,"held":false,"events":[]}`, string(requestNext(t, spoke, "other", http.StatusOK)))
	asSubject("first")
	require.Equal(t, issue.UID, nextHit(t, spoke, true))
	asSubject("second")
	raw := requestNext(t, spoke, "shared", http.StatusConflict)
	require.Contains(t, string(raw), "idempotency_mismatch")
	require.NotContains(t, string(raw), issue.UID)
	asSubject("first")
	require.Equal(t, issue.UID, nextHit(t, spoke, false))
}

func TestForwardNextUserIdentity(t *testing.T) {
	for _, route := range []string{"direct", "relay"} {
		t.Run(route, func(t *testing.T) {
			root, spoke, _, issue := newRelayClaimChain(t)
			if route == "direct" {
				spoke = directNextSpoke(t, root, nil)
			}
			first := spoke.userToken
			const second = "second-user-token"
			_, _, err := spoke.store.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
				Actor: "other-member", AdminActor: db.BootstrapActor, PlaintextToken: second,
			})
			require.NoError(t, err)
			require.Equal(t, issue.UID, nextHit(t, spoke, true))
			spoke.userToken = second
			raw := requestNext(t, spoke, "shared", http.StatusConflict)
			require.Contains(t, string(raw), "idempotency_mismatch")
			require.NotContains(t, string(raw), issue.UID)
			spoke.userToken = first
			require.Equal(t, issue.UID, nextHit(t, spoke, false))
		})
	}
}

func TestForwardNextRelaySkipsLeafLease(t *testing.T) {
	root, relay, leaf, issue := newRelayClaimChain(t)
	status, acquired := relayClaimAction(t, leaf, issue.UID, "acquire", "cli")
	require.Equal(t, http.StatusOK, status)
	require.True(t, acquired.Granted)
	require.JSONEq(t, `{"issue":null,"changed":false,"held":false,"events":[]}`, string(requestNext(t, relay, "key", http.StatusOK)))
	// A local caller cannot supply the downstream holder's bound identity.
	lease, err := root.store.ClaimStatus(t.Context(), root.project.ID, issue.UID, time.Now())
	require.NoError(t, err)
	require.NotEmpty(t, lease.Holder.ClientKind)
	body := fmt.Sprintf(`{"ttl_seconds":300,"forwarded_client_kind":%q}`, lease.Holder.ClientKind)
	require.JSONEq(t, `{"issue":null,"changed":false,"held":false,"events":[]}`, string(requestNextBody(t, relay, "spoof", http.StatusOK, body)))
}

func TestForwardNextBlocker(t *testing.T) {
	root, _, _, target := newRelayClaimChain(t)
	n := directNextSpoke(t, root, nil)
	syncRelayMatrixNode(t, n)
	local, err := n.store.IssueByUID(t.Context(), target.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	blocker, _, err := n.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: n.project.ID, Title: "blocker", Author: n.account, Priority: new(int64(4))})
	require.NoError(t, err)
	_, _, err = n.store.CreateLinkAndEvent(t.Context(), db.CreateLinkParams{FromIssueID: blocker.ID, ToIssueID: local.ID, Type: "blocks", Author: n.account}, db.LinkEventParams{EventType: "issue.linked", EventIssueID: blocker.ID, FromShortID: blocker.ShortID, FromUID: blocker.UID, ToShortID: local.ShortID, ToUID: local.UID, Actor: n.account})
	require.NoError(t, err)
	require.Equal(t, blocker.UID, nextHit(t, n, true))
	require.JSONEq(t, `{"issue":null,"changed":false,"held":false,"events":[]}`, string(requestNext(t, n, "again", 200)))
}

func TestForwardNextFailure(t *testing.T) {
	for _, scenario := range []string{"old", "local-only", "unsupported", "outage", "route", "lost", "pull", "grant", "credential", "blank-token"} {
		t.Run(scenario, func(t *testing.T) {
			root, _, _, issue := newRelayClaimChain(t)
			n := directNextSpoke(t, root, func(cfg *daemon.ServerConfig) {
				switch scenario {
				case "route":
					cfg.FederationPushPending = func(ctx context.Context, b db.FederationBinding, _ config.FederationCredential) error {
						b.HubProjectID++
						_, err := cfg.DB.UpsertFederationBinding(ctx, b)
						return err
					}
				case "pull":
					cfg.FederationPullOnce = func(context.Context, db.FederationBinding, config.FederationCredential) error {
						return errors.New("offline")
					}
				}
			})
			original := root.handler.Load()
			h := http.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if scenario == "local-only" && strings.HasSuffix(r.URL.Path, "/metadata") {
					// A stale capability bit cannot opt a local-only hub into forwarding.
					_, _ = fmt.Fprintf(w, `{"project_id":%d,"project_uid":%q,"claim_next_ready":true,"api_schema_version":"0.147.0"}`, root.project.ID, root.project.UID)
					return
				}
				if scenario == "old" && strings.HasSuffix(r.URL.Path, "/metadata") {
					_, _ = fmt.Fprintf(w, `{"project_id":%d,"project_uid":%q}`, root.project.ID, root.project.UID)
					return
				}
				if scenario == "unsupported" && strings.HasSuffix(r.URL.Path, "/ready/actions/claim") {
					w.WriteHeader(http.StatusConflict)
					_, _ = io.WriteString(w, `{"error":{"code":"federated_claim_next_unsupported","hint":"kata next --project hub-project"}}`)
					return
				}
				if scenario == "lost" && strings.HasSuffix(r.URL.Path, "/ready/actions/claim") {
					recorder := httptest.NewRecorder()
					(*original).ServeHTTP(recorder, r)
					conn, _, err := http.NewResponseController(w).Hijack()
					if err == nil {
						_ = conn.Close()
					}
					return
				}
				(*original).ServeHTTP(w, r)
			}))
			root.handler.Store(&h)
			switch scenario {
			case "outage":
				root.http.Close()
			case "grant", "credential", "blank-token":
				c := n.credential
				switch scenario {
				case "blank-token":
					c.Token, c.Capabilities = " ", ""
				case "grant":
					c.Capabilities = "pull,push"
				case "credential":
					c.HubProjectID++
				}
				require.NoError(t, n.credentials.StoreFederationCredential(t.Context(), n.project.UID, c))
			}
			status, code := 503, "federation_offline"
			body := `{"ttl_seconds":300,"actor":"spoof"}`
			switch scenario {
			case "old", "local-only", "unsupported":
				body = `{"ttl_seconds":300,"labels":["queue","bug"],"exclude_labels":["blocked","waiting"]}`
				status, code = 409, "federated_claim_next_unsupported"
			case "grant":
				status, code = 403, "auth_invalid"
			case "lost", "pull":
				status, code = 504, "claim_pending"
			}
			raw := requestNextBody(t, n, "shared", status, body)
			var envelope api.ErrorEnvelope
			require.NoError(t, json.Unmarshal(raw, &envelope))
			require.Equal(t, code, envelope.Error.Code, string(raw))
			if code == "federated_claim_next_unsupported" {
				require.Contains(t, envelope.Error.Hint, "kata next --unowned --project direct-project --label queue --label bug --no-label blocked --no-label waiting")
				require.Contains(t, envelope.Error.Hint, "kata claim <ref> --if-unowned --ttl <duration> --project direct-project")
				require.Contains(t, envelope.Error.Hint, "the same duration")
			}
			current, err := root.store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			if code == "claim_pending" {
				require.Equal(t, true, envelope.Error.Data["sent"])
				require.NotNil(t, current.Owner)
				if scenario == "lost" {
					root.handler.Store(original)
					require.Equal(t, issue.UID, nextHit(t, n, false))
				}
			} else {
				require.Nil(t, current.Owner)
				if status == 503 {
					require.Equal(t, false, envelope.Error.Data["sent"])
				}
			}
		})
	}
}

// Model a background pull winning the insert after the foreground pull has
// started, but before either has materialized the assignment or moved the cursor.
type overlappingNextPull struct{ db.Storage }

func (s overlappingNextPull) InsertRemoteEvents(ctx context.Context, projectID int64, events []db.RemoteEvent) ([]bool, error) {
	if _, err := s.Storage.InsertRemoteEvents(ctx, projectID, events); err != nil {
		return nil, err
	}
	return s.Storage.InsertRemoteEvents(ctx, projectID, events)
}

func (s overlappingNextPull) MaterializeFederatedEvents(ctx context.Context, projectID int64, uids []string) error {
	return db.MaterializeFederatedEvents(ctx, s.Storage, projectID, uids)
}

func TestForwardNextOverlappingPull(t *testing.T) {
	root, _, _, issue := newRelayClaimChain(t)
	var delivered atomic.Bool
	n := directNextSpoke(t, root, func(cfg *daemon.ServerConfig) {
		cfg.FederationPullOnce = func(ctx context.Context, b db.FederationBinding, c config.FederationCredential) error {
			return federation.SyncFederationPullOnlyOnceWithPulledEvents(ctx, overlappingNextPull{cfg.DB}, b, c, clientpkg.Opts{}, func(int64, []db.Event) {
				delivered.Store(true)
			})
		}
	})
	syncRelayMatrixNode(t, n)
	require.Equal(t, issue.UID, nextHit(t, n, true))
	require.Equal(t, issue.UID, nextHit(t, n, false))
	ctx := db.WithRootAttribution(t.Context(), root.signer, root.account)
	renewed, err := root.store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: issue.ID, Actor: root.account, TTL: time.Hour})
	require.NoError(t, err)
	require.Equal(t, "issue.assignment_renewed", renewed.Event.Type)
	require.Equal(t, issue.UID, nextHit(t, n, false))
	require.False(t, delivered.Load(), "overlap must not publish another pull's events")
}

// A turn can advance through an unrelated event before the assignment is
// available. EventsByUIDs reports ErrNotFound until the next turn.
func TestForwardNextPartialPull(t *testing.T) {
	root, _, _, issue := newRelayClaimChain(t)
	n, advance := nextSpokeWithPartialPull(t, root)
	syncRelayMatrixNode(t, n)
	advance()
	require.Equal(t, issue.UID, nextHit(t, n, true))
}

func nextSpokeWithPartialPull(t *testing.T, root *relayMatrixNode) (*relayMatrixNode, func()) {
	t.Helper()
	var partial atomic.Int64
	n := directNextSpoke(t, root, func(cfg *daemon.ServerConfig) {
		pull := cfg.FederationPullOnce
		cfg.FederationPullOnce = func(ctx context.Context, b db.FederationBinding, c config.FederationCredential) error {
			// Simulate consuming a page containing only another project's event.
			if through := partial.Load(); b.PullCursorEventID < through {
				b.PullCursorEventID = through
				_, err := cfg.DB.UpsertFederationBinding(ctx, b)
				return err
			}
			return pull(ctx, b, c)
		}
	})
	return n, func() {
		t.Helper()
		_, _, err := root.store.CreateProjectWithUIDAndEvent(t.Context(), "other-project", n.store.InstanceUID(), root.account)
		require.NoError(t, err)
		through, err := root.store.MaxEventID(t.Context())
		require.NoError(t, err)
		partial.Store(through)
	}
}

func TestForwardNextProjectKey(t *testing.T) {
	root, _, _, issue := newRelayClaimChain(t)
	ctx := db.WithRootAttribution(t.Context(), root.signer, root.account)
	first := directNextSpoke(t, root, nil)
	other := directNextSpoke(t, root, nil)
	require.Equal(t, first.credential.Actor, other.credential.Actor)
	require.Equal(t, issue.UID, nextHit(t, first, true))
	require.Equal(t, issue.UID, nextHit(t, first, false))
	events, err := root.store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: root.project.ID, Types: []string{db.NextClaimResolved}, Limit: 2})
	require.NoError(t, err)
	require.Len(t, events, 1)
	var receipt db.NextClaimReceipt
	require.NoError(t, json.Unmarshal([]byte(events[0].Payload), &receipt))
	require.Equal(t, root.project.UID, receipt.ProjectUID)
	require.Equal(t, "shared", receipt.Key)
	require.Equal(t, issue.UID, receipt.IssueUID)
	second, _, err := root.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: root.project.ID, Title: "another", Author: root.account})
	require.NoError(t, err)
	raw := requestNext(t, other, "shared", 409)
	require.Contains(t, string(raw), "idempotency_mismatch")
	require.NotContains(t, string(raw), issue.UID)
	current, err := root.store.IssueByID(ctx, second.ID)
	require.NoError(t, err)
	require.Nil(t, current.Owner)
}

func TestForwardNextDetached(t *testing.T) {
	ctx := t.Context()
	root, _, _, first := newRelayClaimChain(t)
	n := directNextSpoke(t, root, nil)
	require.Equal(t, first.UID, nextHit(t, n, true))
	require.JSONEq(t, `{"issue":null,"changed":false,"held":false,"events":[]}`, string(requestNext(t, n, "empty", 200)))
	second, _, err := root.store.CreateIssue(db.WithRootAttribution(ctx, root.signer, root.account), db.CreateIssueParams{ProjectID: root.project.ID, Title: "another", Author: root.account})
	require.NoError(t, err)
	syncRelayMatrixNode(t, n)
	_, err = n.store.LeaveFederationReplica(ctx, n.project.ID)
	require.NoError(t, err)
	// An empty selection writes no receipt, so only the claim is retained.
	receipts, err := n.store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: n.project.ID, Types: []string{db.NextClaimResolved}, Limit: 3})
	require.NoError(t, err)
	require.Len(t, receipts, 1)
	require.Equal(t, first.UID, nextHit(t, n, false))
	require.Contains(t, string(requestNextBody(t, n, "shared", 409, `{"ttl_seconds":600}`)), "idempotency_mismatch")
	original := n.userToken
	n.userToken = "other-user-token"
	_, _, err = n.store.CreateAPIToken(ctx, db.CreateAPITokenParams{Actor: "other-member", AdminActor: db.BootstrapActor, PlaintextToken: n.userToken})
	require.NoError(t, err)
	require.Contains(t, string(requestNext(t, n, "shared", 409)), "idempotency_mismatch")
	n.userToken = original
	current, err := n.store.IssueByUID(ctx, second.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Nil(t, current.Owner)
	// The key that found nothing stays unused, so the detached project selects again.
	var local api.ClaimNextReadyIssueResponseBody
	require.NoError(t, json.Unmarshal(requestNext(t, n, "empty", 200), &local))
	require.True(t, local.Changed)
	require.True(t, local.Held)
	require.NotNil(t, local.Issue)
	require.Equal(t, second.UID, local.Issue.UID)
}

func TestForwardNextRejoin(t *testing.T) {
	root, _, _, issue := newRelayClaimChain(t)
	n := directNextSpoke(t, root, nil)
	require.Equal(t, issue.UID, nextHit(t, n, true))
	original := n.credential
	const admin = "bootstrap-test-token"
	status, raw := relayMatrixRequest(t, n, http.MethodPost, fmt.Sprintf("/api/v1/federation/replicas/%d/actions/leave", n.project.ID), n.userToken, map[string]any{"disposition": "detach", "actor": n.account})
	require.Equal(t, http.StatusOK, status, string(raw))
	status, raw = relayMatrixRequest(t, root, http.MethodPost, "/api/v1/federation/enrollments", admin, map[string]any{
		"project_id": root.project.ID, "spoke_instance_uid": n.store.InstanceUID(), "capabilities": original.Capabilities, "actor": original.Actor,
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	var grant api.FederationEnrollmentOut
	require.NoError(t, json.Unmarshal(raw, &grant))
	require.NotEmpty(t, grant.Token)
	require.NotEqual(t, original.Token, grant.Token)
	rejoined, err := daemon.EnsureFederationReplica(t.Context(), n.store, n.credentials, nil, daemon.EnsureFederationReplicaParams{
		HubURL: root.http.URL, HubProjectID: root.project.ID, HubProjectUID: root.project.UID,
		ProjectName: n.project.Name, PushEnabled: true, ReplayHorizonEventID: 1,
		Credential: config.FederationCredential{HubURL: root.http.URL, HubProjectID: root.project.ID, Token: grant.Token, Actor: grant.Actor, Capabilities: grant.Capabilities},
	})
	require.NoError(t, err)
	require.Equal(t, n.project.ID, rejoined.Project.ID)
	credential, found, err := n.credentials.FederationCredential(t.Context(), n.project.UID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, grant.Token, credential.Token)
	require.Equal(t, issue.UID, nextHit(t, n, false))
	replacement := directNextSpoke(t, root, nil)
	raw = requestNext(t, replacement, "shared", 409)
	require.Contains(t, string(raw), "idempotency_mismatch")
}

func TestForwardNextClosed(t *testing.T) {
	root, _, _, issue := newRelayClaimChain(t)
	n := directNextSpoke(t, root, nil)
	require.Equal(t, issue.UID, nextHit(t, n, true))
	ctx := db.WithRootAttribution(t.Context(), root.signer, root.account)
	_, _, _, err := root.store.CloseIssue(ctx, issue.ID, "done", root.account, "", nil)
	require.NoError(t, err)
	require.Equal(t, "closed", replayUnheld(t, n, issue.UID).Status)
}

func replayUnheld(t *testing.T, n *relayMatrixNode, issueUID string) *api.IssueOut {
	t.Helper()
	raw := requestNext(t, n, "shared", 200)
	var out api.ClaimNextReadyIssueResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
	require.False(t, out.Held)
	require.False(t, out.Changed)
	require.Empty(t, out.Events)
	require.Nil(t, out.Event)
	require.Nil(t, out.Assignment)
	require.NotNil(t, out.Issue)
	require.Equal(t, issueUID, out.Issue.UID)
	return out.Issue
}

func TestForwardNextEmptyRetry(t *testing.T) {
	root, _, _, issue := newRelayClaimChain(t)
	n := directNextSpoke(t, root, nil)
	require.Equal(t, issue.UID, nextHit(t, n, true))
	require.JSONEq(t, `{"issue":null,"changed":false,"held":false,"events":[]}`, string(requestNext(t, n, "empty", 200)))
	ctx := db.WithRootAttribution(t.Context(), root.signer, root.account)
	second, _, err := root.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: root.project.ID, Title: "another", Author: root.account})
	require.NoError(t, err)

	// An empty result leaves the key unused, so the hub selects again.
	// Once that retry claims, the key replays like any other claim.
	require.Equal(t, second.UID, nextHitWithKey(t, n, "empty", true))
	require.Equal(t, second.UID, nextHitWithKey(t, n, "empty", false))
	require.Equal(t, issue.UID, nextHit(t, n, false))
}

func TestForwardNextDeleted(t *testing.T) {
	root, _, _, issue := newRelayClaimChain(t)
	n := directNextSpoke(t, root, nil)
	require.Equal(t, issue.UID, nextHit(t, n, true))
	ctx := db.WithRootAttribution(t.Context(), root.signer, root.account)
	_, _, _, err := root.store.SoftDeleteIssue(ctx, issue.ID, root.account, "removed")
	require.NoError(t, err)
	raw := requestNext(t, n, "shared", 409)
	require.Contains(t, string(raw), "idempotency_unavailable")
	require.NotContains(t, string(raw), issue.UID)
}

// The authority's clock may reach expiry before the spoke's clock.
func TestForwardNextHubNoLongerHolds(t *testing.T) {
	root, _, _, issue := newRelayClaimChain(t)
	n := directNextSpoke(t, root, nil)
	require.Equal(t, issue.UID, nextHit(t, n, true))
	original := root.handler.Load()
	h := http.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/ready/actions/claim") {
			(*original).ServeHTTP(w, r)
			return
		}
		recorder := httptest.NewRecorder()
		(*original).ServeHTTP(recorder, r)
		var reply api.ClaimNextReadyIssueResponseBody
		if err := json.Unmarshal(recorder.Body.Bytes(), &reply); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		reply.Held = false
		_ = json.MarshalWrite(w, reply)
	}))
	root.handler.Store(&h)
	replayUnheld(t, n, issue.UID)
}

type receiptPullStore struct {
	db.Storage
	materialized bool
}

func (s *receiptPullStore) MaterializeFederatedProject(ctx context.Context, projectID int64) error {
	s.materialized = true
	return s.Storage.MaterializeFederatedProject(ctx, projectID)
}

func TestForwardNextReceiptOnlyPull(t *testing.T) {
	ctx := t.Context()
	root, issue := newDirectNextHub(t)
	n := directNextSpoke(t, root, nil)
	syncRelayMatrixNode(t, n)
	// Limit the hub to one event per page so the claim pull stops at the
	// assignment. The receipt must arrive on the next pull by itself.
	original := root.handler.Load()
	h := http.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/federation/events") {
			query := r.URL.Query()
			query.Set("limit", "1")
			r.URL.RawQuery = query.Encode()
		}
		(*original).ServeHTTP(w, r)
	}))
	root.handler.Store(&h)
	require.Equal(t, issue.UID, nextHit(t, n, true))
	history, err := root.store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: root.project.ID, Limit: 100})
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(history), 2)
	receipt := history[len(history)-1]
	require.Equal(t, db.NextClaimResolved, receipt.Type)
	before, err := n.store.FederationBindingByProject(ctx, n.project.ID)
	require.NoError(t, err)
	require.Equal(t, history[len(history)-2].ID, before.PullCursorEventID)
	_, err = n.store.EventsByUIDs(ctx, n.project.ID, []string{receipt.UID})
	require.ErrorIs(t, err, db.ErrNotFound)
	_, _, token, _, err := n.store.MCPEventsRematch(ctx)
	require.NoError(t, err)
	store := &receiptPullStore{Storage: n.store}
	var delivered []db.Event
	err = federation.SyncFederationPullOnlyOnceWithPulledEvents(ctx, store, before, n.credential, clientpkg.Opts{}, func(_ int64, events []db.Event) { delivered = append(delivered, events...) }, n.credentials)
	require.NoError(t, err)
	after, err := n.store.FederationBindingByProject(ctx, n.project.ID)
	require.NoError(t, err)
	require.Equal(t, receipt.ID, after.PullCursorEventID)
	stored, err := n.store.EventsByUIDs(ctx, n.project.ID, []string{receipt.UID})
	require.NoError(t, err)
	require.Len(t, stored, 1)
	require.Empty(t, delivered)
	_, _, afterToken, _, err := n.store.MCPEventsRematch(ctx)
	require.NoError(t, err)
	require.Equal(t, token, afterToken, "receipt must not trigger an MCP rematch")
	require.False(t, store.materialized, "a receipt-only page must not rebuild the project")
}

func TestForwardNextMoveBeforeResetPull(t *testing.T) {
	root, issue := newDirectNextHub(t)
	ctx := t.Context()
	dest, err := root.store.CreateProject(ctx, "destination")
	require.NoError(t, err)
	_, err = root.store.EnableProjectFederation(ctx, dest.ID, root.account)
	require.NoError(t, err)
	var purgeID atomic.Int64
	n := directNextSpoke(t, root, func(cfg *daemon.ServerConfig) {
		pull := cfg.FederationPullOnce
		cfg.FederationPullOnce = func(pullCtx context.Context, b db.FederationBinding, c config.FederationCredential) error {
			// The hub has confirmed the lease. Move it away and back before
			// the spoke sees a snapshot with that same owner and expiry.
			if other := purgeID.Swap(0); other != 0 {
				for _, to := range []int64{dest.ID, root.project.ID} {
					current, err := root.store.IssueByID(ctx, issue.ID)
					if err != nil {
						return err
					}
					if _, err := root.store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: current.ProjectID, ToProjectID: to, IfMatchRev: current.Revision, Actor: root.account}); err != nil {
						return err
					}
				}
				if _, err := root.store.PurgeIssue(ctx, other, root.account, nil); err != nil {
					return err
				}
			}
			return pull(pullCtx, b, c)
		}
	})
	require.Equal(t, issue.UID, nextHit(t, n, true))
	other, _, err := root.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: root.project.ID, Title: "unrelated", Author: root.account})
	require.NoError(t, err)
	purgeID.Store(other.ID)
	out := replayUnheld(t, n, issue.UID)
	require.Equal(t, &root.account, out.Owner)
	require.NotNil(t, out.AssignmentExpiresOn)
}

func TestForwardNextHubCapability(t *testing.T) {
	root, _, _, issue := newRelayClaimChain(t)
	n := directNextSpoke(t, root, nil)
	original := root.handler.Load()
	var probes atomic.Int32
	var refuse atomic.Bool
	h := http.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/federation/metadata") {
			probes.Add(1)
		}
		if refuse.Load() && strings.HasSuffix(r.URL.Path, "/ready/actions/claim") {
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":{"code":"federated_claim_next_unsupported"}}`)
			return
		}
		(*original).ServeHTTP(w, r)
	}))
	root.handler.Store(&h)
	require.Equal(t, issue.UID, nextHit(t, n, true))
	require.Equal(t, issue.UID, nextHit(t, n, false))
	require.Equal(t, int32(1), probes.Load())
	refuse.Store(true)
	require.Contains(t, string(requestNext(t, n, "shared", 409)), "federated_claim_next_unsupported")
	refuse.Store(false)
	require.Equal(t, issue.UID, nextHit(t, n, false))
	require.Equal(t, int32(2), probes.Load())

	// A rebind must probe the new endpoint before sending any mutation.
	var requests atomic.Int32
	replacement := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if !strings.HasSuffix(r.URL.Path, "/federation/metadata") {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"claim_next_ready":true,"api_schema_version":"0.147.0"}`)
	}))
	t.Cleanup(replacement.Close)
	_, err := n.store.RebindFederationBinding(t.Context(), db.RebindFederationBindingParams{
		ProjectID: n.project.ID, ExpectedHubURL: root.http.URL, HubProjectID: root.project.ID, HubProjectUID: root.project.UID, TargetHubURL: replacement.URL,
	})
	require.NoError(t, err)
	n.credential.HubURL = replacement.URL
	require.NoError(t, n.credentials.StoreFederationCredential(t.Context(), n.project.UID, n.credential))
	require.Contains(t, string(requestNext(t, n, "shared", 409)), "federated_claim_next_unsupported")
	require.Equal(t, int32(1), requests.Load())
}

func TestForwardNextDetachedBeforePull(t *testing.T) {
	ctx := t.Context()
	root, _, _, issue := newRelayClaimChain(t)
	n := directNextSpoke(t, root, func(cfg *daemon.ServerConfig) {
		cfg.FederationPullOnce = func(context.Context, db.FederationBinding, config.FederationCredential) error {
			return errors.New("offline")
		}
	})
	syncRelayMatrixNode(t, n)
	before, err := n.store.MaxEventID(ctx)
	require.NoError(t, err)
	require.Contains(t, string(requestNext(t, n, "shared", 504)), "claim_pending")
	current, err := root.store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.Equal(t, &root.account, current.Owner)
	// No local event distinguishes this request from a key never sent.
	after, err := n.store.MaxEventID(ctx)
	require.NoError(t, err)
	require.Equal(t, before, after)
	_, err = n.store.LeaveFederationReplica(ctx, n.project.ID)
	require.NoError(t, err)
	receipts, err := n.store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: n.project.ID, Types: []string{db.NextClaimResolved}, Limit: 1})
	require.NoError(t, err)
	require.Empty(t, receipts)
}

func TestForwardNextKeyLength(t *testing.T) {
	root, _, _, issue := newRelayClaimChain(t)
	n := directNextSpoke(t, root, nil)
	original := root.handler.Load()
	var requests atomic.Int32
	h := http.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		(*original).ServeHTTP(w, r)
	}))
	root.handler.Store(&h)
	key := strings.Repeat("k", 256)
	raw := requestNext(t, n, key+"x", http.StatusBadRequest)
	require.Contains(t, string(raw), "validation")
	require.Zero(t, requests.Load(), "an invalid key must not reach the hub")
	require.Equal(t, issue.UID, nextHitWithKey(t, n, key, true))
}
