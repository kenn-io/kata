package claimapi

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"
	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"go.kenn.io/kit/textcut"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/search"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/federationcoord"
	"go.kenn.io/kata/internal/federationsigning"
	"go.kenn.io/kata/internal/federationsigning/signingpolicy"
	"go.kenn.io/kata/internal/httpurl"
	"go.kenn.io/kata/internal/projectscope"
	"go.kenn.io/kata/internal/teammate/selection"
	"go.kenn.io/kata/pkg/client/generated"
)

// Register adds the routes for issue claims.
func Register(humaAPI huma.API, _ *http.ServeMux, cfg httpd.Config) {
	registerClaimHandlers(humaAPI, cfg)
}

// projectScopedClaimActionEvent rewrites the lease action response's event
// through the typed issue-scoped projection. Unscoped callers are untouched.
func projectScopedClaimActionEvent(
	ctx context.Context, store db.Storage, body *api.ClaimActionResponseBody,
) error {
	if httpd.IssueScopeFromContext(ctx) == nil || body == nil || body.Event == nil {
		return nil
	}
	projected, err := httpd.ScopedMutationEvent(ctx, store, body.Event)
	if err != nil {
		return err
	}
	body.Event = projected
	return nil
}

func registerClaimHandlers(humaAPI huma.API, cfg httpd.Config) {
	huma.Register(humaAPI, huma.Operation{
		OperationID: "acquireIssueLease",
		Method:      http.MethodPost,
		Path:        "/api/v1/projects/{project_id}/issues/{ref}/lease/actions/acquire",
	}, func(ctx context.Context, in *api.ClaimActionRequest) (*api.ClaimActionResponse, error) {
		ctx, principal, err := httpd.ResolveClaimPrincipal(ctx, cfg, in.ProjectID, in.Authorization, in.Body,
			httpd.FederationTransportOperation("acquireIssueLease"), true)
		if err != nil {
			return nil, err
		}
		issue, err := LocateClaimIssue(ctx, cfg.DB, in.ProjectID, in.Ref)
		if err != nil {
			return nil, err
		}
		if issue.ProjectID != in.ProjectID {
			ctx, principal, err = httpd.ResolveClaimPrincipal(ctx, cfg, issue.ProjectID, in.Authorization, in.Body,
				httpd.FederationTransportOperation("acquireIssueLease"), true)
			if err != nil {
				return nil, err
			}
		}
		ctx, err = httpd.AuthorizeHostProjectScope(ctx, []int64{issue.ProjectID}, nil, false)
		if err != nil {
			return nil, err
		}
		issue, err = httpd.ActiveIssueByRef(ctx, cfg.DB, issue.ProjectID, issue.UID, db.IncludeDeletedNo)
		if err != nil {
			return nil, err
		}
		body, err := handleClaimAcquire(ctx, cfg, issue.ProjectID, issue.UID, in.Body, principal.ClaimPrincipal)
		if err != nil {
			return nil, err
		}
		if err := projectScopedClaimActionEvent(ctx, cfg.DB, &body); err != nil {
			return nil, err
		}
		return &api.ClaimActionResponse{Body: body}, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "renewIssueLease",
		Method:      http.MethodPost,
		Path:        "/api/v1/projects/{project_id}/issues/{ref}/lease/actions/renew",
	}, func(ctx context.Context, in *api.ClaimActionRequest) (*api.ClaimActionResponse, error) {
		ctx, principal, err := httpd.ResolveClaimPrincipal(ctx, cfg, in.ProjectID, in.Authorization, in.Body,
			httpd.FederationTransportOperation("renewIssueLease"), true)
		if err != nil {
			return nil, err
		}
		issue, err := LocateClaimIssue(ctx, cfg.DB, in.ProjectID, in.Ref)
		if err != nil {
			return nil, err
		}
		if issue.ProjectID != in.ProjectID {
			ctx, principal, err = httpd.ResolveClaimPrincipal(ctx, cfg, issue.ProjectID, in.Authorization, in.Body,
				httpd.FederationTransportOperation("renewIssueLease"), true)
			if err != nil {
				return nil, err
			}
		}
		ctx, err = httpd.AuthorizeHostProjectScope(ctx, []int64{issue.ProjectID}, nil, false)
		if err != nil {
			return nil, err
		}
		issue, err = httpd.ActiveIssueByRef(ctx, cfg.DB, issue.ProjectID, issue.UID, db.IncludeDeletedNo)
		if err != nil {
			return nil, err
		}
		body, err := handleClaimRenew(ctx, cfg, issue.ProjectID, issue.UID, in.Body, principal.ClaimPrincipal)
		if err != nil {
			return nil, err
		}
		if err := projectScopedClaimActionEvent(ctx, cfg.DB, &body); err != nil {
			return nil, err
		}
		return &api.ClaimActionResponse{Body: body}, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "releaseIssueLease",
		Method:      http.MethodPost,
		Path:        "/api/v1/projects/{project_id}/issues/{ref}/lease/actions/release",
	}, func(ctx context.Context, in *api.ClaimActionRequest) (*api.ClaimActionResponse, error) {
		ctx, principal, err := httpd.ResolveClaimPrincipal(ctx, cfg, in.ProjectID, in.Authorization, in.Body,
			httpd.FederationTransportOperation("releaseIssueLease"), true)
		if err != nil {
			return nil, err
		}
		issue, err := LocateClaimIssue(ctx, cfg.DB, in.ProjectID, in.Ref)
		if err != nil {
			return nil, err
		}
		if issue.ProjectID != in.ProjectID {
			ctx, principal, err = httpd.ResolveClaimPrincipal(ctx, cfg, issue.ProjectID, in.Authorization, in.Body,
				httpd.FederationTransportOperation("releaseIssueLease"), true)
			if err != nil {
				return nil, err
			}
		}
		ctx, err = httpd.AuthorizeHostProjectScope(ctx, []int64{issue.ProjectID}, nil, false)
		if err != nil {
			return nil, err
		}
		issue, err = httpd.ActiveIssueByRef(ctx, cfg.DB, issue.ProjectID, issue.UID, db.IncludeDeletedNo)
		if err != nil {
			return nil, err
		}
		body, err := handleClaimRelease(ctx, cfg, issue.ProjectID, issue.UID, in.Body, principal.ClaimPrincipal)
		if err != nil {
			return nil, err
		}
		if err := projectScopedClaimActionEvent(ctx, cfg.DB, &body); err != nil {
			return nil, err
		}
		return &api.ClaimActionResponse{Body: body}, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "forceReleaseIssueLease",
		Method:      http.MethodPost,
		Path:        "/api/v1/projects/{project_id}/issues/{ref}/lease/actions/force_release",
	}, func(ctx context.Context, in *api.ClaimActionRequest) (*api.ClaimActionResponse, error) {
		ctx, principal, err := httpd.ResolveClaimPrincipal(ctx, cfg, in.ProjectID, in.Authorization, in.Body,
			httpd.FederationTransportOperation("forceReleaseIssueLease"), false)
		if err != nil {
			return nil, err
		}
		if httpd.IssueScopeFromContext(ctx) != nil {
			return nil, api.NewError(http.StatusForbidden, "scoped_operation_forbidden",
				"operation is not available to an issue-scoped credential", "", nil)
		}
		issue, err := locateClaimIssueWithDeleted(ctx, cfg.DB, in.ProjectID, in.Ref, db.IncludeDeletedYes)
		if err != nil {
			return nil, err
		}
		if issue.ProjectID != in.ProjectID {
			ctx, principal, err = httpd.ResolveClaimPrincipal(ctx, cfg, issue.ProjectID, in.Authorization, in.Body,
				httpd.FederationTransportOperation("forceReleaseIssueLease"), false)
			if err != nil {
				return nil, err
			}
		}
		ctx, err = httpd.AuthorizeHostProjectScope(ctx, []int64{issue.ProjectID}, nil, false)
		if err != nil {
			return nil, err
		}
		issue, err = httpd.ActiveIssueByRef(ctx, cfg.DB, issue.ProjectID, issue.UID, db.IncludeDeletedYes)
		if err != nil {
			return nil, err
		}
		if err := requireHubClaimBinding(ctx, cfg.DB, issue.ProjectID); err != nil {
			return nil, err
		}
		actor := httpd.ActorFor(ctx, strings.TrimSpace(in.Body.Actor))
		if principal.IdentityToken {
			actor = principal.Holder
		}
		if actor == "" {
			actor = "admin"
		}
		reason := strings.TrimSpace(in.Body.Reason)
		if reason == "" {
			reason = "admin_force_release"
		}
		result, err := cfg.DB.ForceReleaseClaim(ctx, db.ForceReleaseClaimParams{
			ProjectID: issue.ProjectID,
			IssueRef:  issue.UID,
			Actor:     actor,
			Reason:    reason,
			Now:       time.Now().UTC(),
		})
		if err != nil {
			if errors.Is(err, db.ErrClaimExpired) {
				cfg.Publish().EventsByProject(result.Events)
			}
			return nil, StoreAPIError(err)
		}
		cfg.Publish().EventsByProject(result.Events)
		if result.Event != nil {
			cfg.Publish().Event(result.Event.ProjectID, *result.Event)
		}
		return &api.ClaimActionResponse{Body: claimResultBody(result)}, nil
	})

	huma.Register(humaAPI, huma.Operation{
		OperationID: "getIssueLeaseStatus",
		Method:      http.MethodGet,
		Path:        "/api/v1/projects/{project_id}/issues/{ref}/lease",
	}, func(ctx context.Context, in *api.ClaimStatusRequest) (*api.ClaimStatusResponse, error) {
		ctx, claimActor, err := httpd.AuthorizeClaimStatusRead(ctx, cfg, in.ProjectID, in.Authorization)
		if err != nil {
			return nil, err
		}
		// Spokes check the lease before restoring a soft-deleted issue.
		issue, err := locateClaimIssueWithDeleted(ctx, cfg.DB, in.ProjectID, in.Ref, db.IncludeDeletedYes)
		if err != nil {
			return nil, err
		}
		if issue.ProjectID != in.ProjectID {
			ctx, claimActor, err = httpd.AuthorizeClaimStatusRead(ctx, cfg, issue.ProjectID, in.Authorization)
			if err != nil {
				return nil, err
			}
		}
		ctx, err = httpd.AuthorizeHostProjectScope(ctx, []int64{issue.ProjectID}, nil, false)
		if err != nil {
			return nil, err
		}
		issue, err = httpd.ActiveIssueByRef(ctx, cfg.DB, issue.ProjectID, issue.UID, db.IncludeDeletedYes)
		if err != nil {
			return nil, err
		}
		body, err := handleClaimStatus(ctx, cfg, issue.ProjectID, issue.UID, claimActor)
		if err != nil {
			return nil, err
		}
		return &api.ClaimStatusResponse{Body: body}, nil
	})
}

// LocateClaimIssue selects routing identity before the current project's claim
// credential and host scope are checked. Enrollment authorization restricts DB
// reads to the route project even when the enrollment permits both projects.
// Callers must reauthorize and use ActiveIssueByRef before accessing lease state.
func LocateClaimIssue(ctx context.Context, store db.Storage, projectID int64, ref string) (db.Issue, error) {
	return locateClaimIssueWithDeleted(ctx, store, projectID, ref, db.IncludeDeletedNo)
}

func locateClaimIssueWithDeleted(ctx context.Context, store db.Storage, projectID int64, ref string, include db.IncludeDeleted) (db.Issue, error) {
	if _, err := httpd.ActiveProjectByID(ctx, store, projectID); err != nil {
		return db.Issue{}, err
	}
	return httpd.ResolveIssueRef(db.WithAuthorizedProjects(ctx, nil), store, projectID, ref, include)
}

func handleClaimAcquire(
	ctx context.Context,
	cfg httpd.Config,
	projectID int64,
	ref string,
	body api.ClaimActionBody,
	principal db.ClaimPrincipal,
) (api.ClaimActionResponseBody, error) {
	started := time.Now()
	queuedAge := db.ClaimReceivedAge(body.QueuedAgeSeconds)
	finishTransport, err := BeginClaimFederationTransport(ctx, cfg, projectID)
	if err != nil {
		return api.ClaimActionResponseBody{}, err
	}
	defer finishTransport()

	binding, err := claimBinding(ctx, cfg.DB, projectID)
	if err != nil {
		return api.ClaimActionResponseBody{}, err
	}
	incomingPrincipal := principal
	principal = boundSpokeClaimPrincipal(binding, incomingPrincipal, cfg.DB.InstanceUID())
	expired := func() bool {
		return queuedAge > 0 && db.PendingClaimExpired(db.PendingClaimRequest{
			ClaimKind: claimKindOrDefault(body.ClaimKind), TTLSeconds: &body.TTLSeconds,
			RequestedAt: started.Add(-queuedAge),
		}, time.Now())
	}
	if binding.Role == db.FederationRoleHub {
		if expired() {
			return api.ClaimActionResponseBody{}, api.NewError(http.StatusConflict, "claim_request_stale", "queued claim expired", "", nil)
		}
		result, err := cfg.DB.AcquireClaim(ctx, db.AcquireClaimParams{
			ProjectID: projectID,
			IssueRef:  ref,
			Principal: principal,
			ClaimKind: claimKindOrDefault(body.ClaimKind),
			TTL:       ttlDuration(body.TTLSeconds),
			Purpose:   strings.TrimSpace(body.Purpose),
			Now:       time.Now().UTC(),
		})
		if err != nil {
			if errors.Is(err, db.ErrClaimDenied) {
				return claimResultBody(result), nil
			}
			return api.ClaimActionResponseBody{}, StoreAPIError(err)
		}
		cfg.Publish().EventsByProject(result.Events)
		if result.Event != nil {
			cfg.Publish().Event(projectID, *result.Event)
		}
		if err := httpd.FederationFailpoint("after_claim_grant_commit_before_response"); err != nil {
			return api.ClaimActionResponseBody{}, api.NewError(http.StatusInternalServerError, "federation_failpoint", err.Error(), "", nil)
		}
		return claimResultBody(result), nil
	}
	remote, cred, err := ClaimForwardClient(ctx, cfg, binding)
	if err != nil {
		return api.ClaimActionResponseBody{}, err
	}
	if expired() {
		return api.ClaimActionResponseBody{}, api.NewError(http.StatusConflict, "claim_request_stale", "queued claim expired", "", nil)
	}
	pendingPrincipal := principal
	if binding.RelayConfig != nil && incomingPrincipal.HolderInstanceUID != cfg.DB.InstanceUID() {
		pendingPrincipal = incomingPrincipal
	}
	forwarded := forwardedClaimRequest(body, principal)
	if queuedAge > 0 {
		forwarded.QueuedAgeSeconds = db.ClaimAgeSeconds(queuedAge + time.Since(started))
	}
	resp, err := remote.AcquireClaim(ctx, cred.HubProjectID, ref, forwarded)
	if err != nil {
		if isTransportClaimError(err) {
			if queuedAge > 0 {
				queuedAge += time.Since(started)
			}
			pending, enqueueErr := cfg.DB.EnqueuePendingClaim(ctx, db.PendingClaimParams{
				ProjectID: projectID,
				IssueRef:  ref,
				Principal: pendingPrincipal,
				ClaimKind: claimKindOrDefault(body.ClaimKind),
				TTL:       ttlDuration(body.TTLSeconds),
				Purpose:   strings.TrimSpace(body.Purpose),
				Now:       time.Now().UTC(),
				QueuedAge: queuedAge,
			})
			if enqueueErr != nil {
				return api.ClaimActionResponseBody{}, StoreAPIError(enqueueErr)
			}
			return api.ClaimActionResponseBody{
				Pending:    true,
				RequestUID: pending.RequestUID,
				Holder:     claimPrincipalOut(pendingPrincipal),
			}, nil
		}
		return api.ClaimActionResponseBody{}, ClaimForwardError(err)
	}
	if resp.Pending && !resp.Granted && resp.Lease == nil && resp.Claim == nil {
		issue, err := httpd.ActiveIssueByRef(ctx, cfg.DB, projectID, ref, db.IncludeDeletedNo)
		if err != nil {
			return api.ClaimActionResponseBody{}, StoreAPIError(err)
		}
		pending, err := cfg.DB.ListPendingClaimRequestsForIssue(ctx, projectID, issue.UID, 0)
		if err != nil {
			return api.ClaimActionResponseBody{}, StoreAPIError(err)
		}
		requestUID := ""
		for _, request := range pending {
			if request.Holder != pendingPrincipal.Holder || request.ClientKind != pendingPrincipal.ClientKind {
				continue
			}
			if request.HolderInstanceUID == pendingPrincipal.HolderInstanceUID {
				requestUID = request.RequestUID
				break
			}
			if request.HolderInstanceUID == "" {
				requestUID = request.RequestUID
			}
		}
		if requestUID != "" {
			if err := cfg.DB.MarkPendingClaimAccepted(ctx, requestUID, db.PendingClaimAcceptedPrefix, time.Now().UTC()); err != nil {
				return api.ClaimActionResponseBody{}, StoreAPIError(err)
			}
		}
	}
	resp = remapRelayClaimActionResponse(resp, binding, cfg.DB.InstanceUID(), principal, incomingPrincipal)
	resp, err = remapCachedClaimActionResponse(ctx, cfg.DB, projectID, ref, resp)
	if err != nil {
		return api.ClaimActionResponseBody{}, StoreAPIError(err)
	}
	if err := applyForwardedClaimAction(ctx, cfg.DB, projectID, ref, resp, true); err != nil {
		return api.ClaimActionResponseBody{}, StoreAPIError(err)
	}
	return resp, nil
}

func handleClaimRenew(
	ctx context.Context,
	cfg httpd.Config,
	projectID int64,
	ref string,
	body api.ClaimActionBody,
	principal db.ClaimPrincipal,
) (api.ClaimActionResponseBody, error) {
	finishTransport, err := BeginClaimFederationTransport(ctx, cfg, projectID)
	if err != nil {
		return api.ClaimActionResponseBody{}, err
	}
	defer finishTransport()

	binding, err := claimBinding(ctx, cfg.DB, projectID)
	if err != nil {
		return api.ClaimActionResponseBody{}, err
	}
	incomingPrincipal := principal
	principal = boundSpokeClaimPrincipal(binding, incomingPrincipal, cfg.DB.InstanceUID())
	if binding.Role == db.FederationRoleHub {
		result, err := cfg.DB.RenewClaim(ctx, db.RenewClaimParams{
			ProjectID: projectID,
			IssueRef:  ref,
			Principal: principal,
			TTL:       ttlDuration(body.TTLSeconds),
			Now:       time.Now().UTC(),
		})
		if err != nil {
			if errors.Is(err, db.ErrClaimExpired) {
				cfg.Publish().EventsByProject(result.Events)
			}
			return api.ClaimActionResponseBody{}, StoreAPIError(err)
		}
		cfg.Publish().EventsByProject(result.Events)
		return claimResultBody(result), nil
	}
	remote, cred, err := ClaimForwardClient(ctx, cfg, binding)
	if err != nil {
		return api.ClaimActionResponseBody{}, err
	}
	resp, err := remote.RenewClaim(ctx, cred.HubProjectID, ref, forwardedClaimRequest(body, principal))
	if err != nil {
		return api.ClaimActionResponseBody{}, ClaimForwardError(err)
	}
	resp = remapRelayClaimActionResponse(resp, binding, cfg.DB.InstanceUID(), principal, incomingPrincipal)
	resp, err = remapCachedClaimActionResponse(ctx, cfg.DB, projectID, ref, resp)
	if err != nil {
		return api.ClaimActionResponseBody{}, StoreAPIError(err)
	}
	if err := applyForwardedClaimAction(ctx, cfg.DB, projectID, ref, resp, true); err != nil {
		return api.ClaimActionResponseBody{}, StoreAPIError(err)
	}
	return resp, nil
}

func handleClaimRelease(
	ctx context.Context,
	cfg httpd.Config,
	projectID int64,
	ref string,
	body api.ClaimActionBody,
	principal db.ClaimPrincipal,
) (api.ClaimActionResponseBody, error) {
	finishTransport, err := BeginClaimFederationTransport(ctx, cfg, projectID)
	if err != nil {
		return api.ClaimActionResponseBody{}, err
	}
	defer finishTransport()

	binding, err := claimBinding(ctx, cfg.DB, projectID)
	if err != nil {
		return api.ClaimActionResponseBody{}, err
	}
	incomingPrincipal := principal
	principal = boundSpokeClaimPrincipal(binding, incomingPrincipal, cfg.DB.InstanceUID())
	if binding.Role == db.FederationRoleHub {
		result, err := cfg.DB.ReleaseClaim(ctx, db.ReleaseClaimParams{
			ProjectID: projectID,
			IssueRef:  ref,
			Principal: principal,
			Reason:    strings.TrimSpace(body.Reason),
			Now:       time.Now().UTC(),
		})
		if err != nil {
			if errors.Is(err, db.ErrClaimExpired) {
				cfg.Publish().EventsByProject(result.Events)
			}
			return api.ClaimActionResponseBody{}, StoreAPIError(err)
		}
		cfg.Publish().EventsByProject(result.Events)
		if result.Event != nil {
			cfg.Publish().Event(projectID, *result.Event)
		}
		return claimResultBody(result), nil
	}
	remote, cred, err := ClaimForwardClient(ctx, cfg, binding)
	if err != nil {
		return api.ClaimActionResponseBody{}, err
	}
	resp, err := remote.ReleaseClaim(ctx, cred.HubProjectID, ref, forwardedClaimRequest(body, principal))
	if err != nil {
		return api.ClaimActionResponseBody{}, ClaimForwardError(err)
	}
	resp = remapRelayClaimActionResponse(resp, binding, cfg.DB.InstanceUID(), principal, incomingPrincipal)
	resp, err = remapCachedClaimActionResponse(ctx, cfg.DB, projectID, ref, resp)
	if err != nil {
		return api.ClaimActionResponseBody{}, StoreAPIError(err)
	}
	if err := applyForwardedClaimAction(ctx, cfg.DB, projectID, ref, resp, false); err != nil {
		return api.ClaimActionResponseBody{}, StoreAPIError(err)
	}
	return resp, nil
}

func handleClaimStatus(ctx context.Context, cfg httpd.Config, projectID int64, ref, actor string) (api.ClaimStatusBody, error) {
	finishTransport, err := BeginClaimFederationTransport(ctx, cfg, projectID)
	if err != nil {
		return api.ClaimStatusBody{}, err
	}
	defer finishTransport()

	binding, err := claimBinding(ctx, cfg.DB, projectID)
	if err != nil {
		return api.ClaimStatusBody{}, err
	}
	if binding.Role == db.FederationRoleHub {
		status, err := cfg.DB.ClaimStatus(ctx, projectID, ref, time.Now().UTC())
		if err != nil {
			return api.ClaimStatusBody{}, StoreAPIError(err)
		}
		cfg.Publish().EventsByProject(status.Events)
		body := claimStatusBody(status)
		body.TimedClaimActor = actor
		return body, nil
	}
	remote, cred, err := ClaimForwardClient(ctx, cfg, binding)
	if err != nil {
		return api.ClaimStatusBody{}, err
	}
	resp, err := remote.ClaimStatus(ctx, cred.HubProjectID, ref)
	if err != nil {
		return api.ClaimStatusBody{}, ClaimForwardError(err)
	}
	resp, err = remapCachedClaimStatus(ctx, cfg.DB, projectID, ref, resp)
	if err != nil {
		return api.ClaimStatusBody{}, StoreAPIError(err)
	}
	issueRef := ref
	lease := resp.Lease
	if lease == nil {
		lease = resp.Claim
	}
	if lease != nil && lease.IssueUID != "" {
		issueRef = lease.IssueUID
	}
	if err := cfg.DB.ApplyClaimStatus(ctx, projectID, issueRef, claimStatusFromAPI(resp)); err != nil {
		return api.ClaimStatusBody{}, StoreAPIError(err)
	}
	return resp, nil
}

func claimBinding(ctx context.Context, store db.Storage, projectID int64) (db.FederationBinding, error) {
	if _, err := httpd.ActiveProjectByID(ctx, store, projectID); err != nil {
		return db.FederationBinding{}, err
	}
	binding, err := store.FederationBindingByProject(ctx, projectID)
	if errors.Is(err, db.ErrNotFound) {
		return db.FederationBinding{}, api.NewError(http.StatusNotFound, "federation_not_found", "project is not federated", "", nil)
	}
	if err != nil {
		return db.FederationBinding{}, httpd.InternalAPIError(err)
	}
	if !binding.Enabled {
		return db.FederationBinding{}, api.NewError(http.StatusConflict, "federated_read_only", "federation binding is disabled", "", nil)
	}
	if binding.Role != db.FederationRoleHub && binding.Role != db.FederationRoleSpoke {
		return db.FederationBinding{}, api.NewError(http.StatusConflict, "federated_read_only", "unknown federation binding role", "", nil)
	}
	return binding, nil
}

// BeginClaimFederationTransport keeps a project's federation binding in place
// while a request talks to its hub. The caller must call the returned function
// when done.
func BeginClaimFederationTransport(
	ctx context.Context,
	cfg httpd.Config,
	projectID int64,
) (func(), error) {
	finish, err := federationcoord.BeginSync(
		ctx,
		federationcoord.Key(cfg.DB.InstanceUID(), projectID),
		cfg.DB,
		projectID,
	)
	if err != nil {
		return nil, httpd.InternalAPIError(fmt.Errorf("coordinate federation claim transport: %w", err))
	}
	return finish, nil
}

func boundSpokeClaimPrincipal(
	binding db.FederationBinding,
	principal db.ClaimPrincipal,
	localInstanceUID string,
) db.ClaimPrincipal {
	return db.BoundSpokeClaimPrincipal(binding, principal, localInstanceUID)
}

func remapRelayClaimActionResponse(
	response api.ClaimActionResponseBody,
	binding db.FederationBinding,
	localInstanceUID string,
	forwarded, incoming db.ClaimPrincipal,
) api.ClaimActionResponseBody {
	if binding.RelayConfig == nil || incoming.HolderInstanceUID == "" ||
		incoming.HolderInstanceUID == localInstanceUID || !claimPrincipalOutMatches(response.Holder, forwarded) {
		return response
	}
	response.Holder = claimPrincipalOut(incoming)
	response.Lease = remapIssueClaimOut(response.Lease, forwarded, incoming)
	response.Claim = remapIssueClaimOut(response.Claim, forwarded, incoming)
	return response
}

func claimPrincipalOutMatches(out api.ClaimPrincipalOut, principal db.ClaimPrincipal) bool {
	return out.HolderInstanceUID == principal.HolderInstanceUID &&
		out.Holder == principal.Holder && out.ClientKind == principal.ClientKind
}

func remapIssueClaimOut(
	claim *api.IssueClaimOut,
	from, to db.ClaimPrincipal,
) *api.IssueClaimOut {
	if claim == nil || claim.HolderInstanceUID != from.HolderInstanceUID ||
		claim.Holder != from.Holder || claim.ClientKind != from.ClientKind {
		return claim
	}
	claim.HolderInstanceUID = to.HolderInstanceUID
	claim.Holder = to.Holder
	claim.ClientKind = to.ClientKind
	return claim
}

func remapCachedClaimStatus(
	ctx context.Context,
	store db.Storage,
	projectID int64,
	issueRef string,
	remote api.ClaimStatusBody,
) (api.ClaimStatusBody, error) {
	if !remote.Held {
		return remote, nil
	}
	remoteLease := remote.Lease
	if remoteLease == nil {
		remoteLease = remote.Claim
	}
	if remoteLease == nil {
		return remote, nil
	}
	cached, err := store.ClaimStatusReadOnly(ctx, projectID, issueRef, time.Now().UTC())
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return remote, nil
		}
		return remote, err
	}
	if !cached.Held || cached.Claim == nil || cached.Claim.ClaimUID != remoteLease.ClaimUID {
		return remote, nil
	}
	remoteHolder := claimPrincipalFromAPI(remote.Holder)
	remote.Holder = claimPrincipalOut(cached.Holder)
	remote.Lease = remapIssueClaimOut(remote.Lease, remoteHolder, cached.Holder)
	remote.Claim = remapIssueClaimOut(remote.Claim, remoteHolder, cached.Holder)
	return remote, nil
}

func remapCachedClaimActionResponse(
	ctx context.Context,
	store db.Storage,
	projectID int64,
	issueRef string,
	remote api.ClaimActionResponseBody,
) (api.ClaimActionResponseBody, error) {
	if remote.Lease == nil && remote.Claim == nil {
		return remote, nil
	}
	status := api.ClaimStatusBody{
		Held:   true,
		Holder: remote.Holder,
		Lease:  remote.Lease,
		Claim:  remote.Claim,
	}
	status, err := remapCachedClaimStatus(ctx, store, projectID, issueRef, status)
	if err != nil {
		return remote, err
	}
	remote.Holder = status.Holder
	remote.Lease = status.Lease
	remote.Claim = status.Claim
	return remote, nil
}

const defaultClaimHubHTTPTimeout = 10 * time.Second

// ClaimForwardClient returns a client for the project's hub and the credential
// it uses.
func ClaimForwardClient(
	ctx context.Context,
	cfg httpd.Config,
	binding db.FederationBinding,
) (*ClaimHubClient, config.FederationCredential, error) {
	return ClaimForwardClientWithTimeout(ctx, cfg, binding, defaultClaimHubHTTPTimeout)
}

// ClaimForwardClientWithTimeout is ClaimForwardClient with its own request
// timeout.
func ClaimForwardClientWithTimeout(
	ctx context.Context,
	cfg httpd.Config,
	binding db.FederationBinding,
	timeout time.Duration,
) (*ClaimHubClient, config.FederationCredential, error) {
	project, err := cfg.DB.ProjectByID(ctx, binding.ProjectID)
	if err != nil {
		return nil, config.FederationCredential{}, StoreAPIError(err)
	}
	cred, _, err := cfg.FederationCredentialStore().FederationCredential(ctx, project.UID)
	if err != nil {
		return nil, config.FederationCredential{}, httpd.InternalAPIError(err)
	}
	return newClaimForwardClientWithTimeout(ctx, binding, cred, timeout)
}

// Show classifies optional setup cancellation before API conversion loses
// the cause. Explicit lease operations keep their existing error mapping.
func showClaimForwardClient(ctx context.Context, cfg httpd.Config, binding db.FederationBinding) (*ClaimHubClient, config.FederationCredential, error) {
	project, err := cfg.DB.ProjectByID(ctx, binding.ProjectID)
	if err != nil {
		return nil, config.FederationCredential{}, err
	}
	cred, _, err := cfg.FederationCredentialStore().FederationCredential(ctx, project.UID)
	if err != nil {
		return nil, config.FederationCredential{}, err
	}
	return NewClaimForwardClient(ctx, binding, cred)
}

// NewClaimForwardClient returns a hub client for a credential that the caller
// already read.
func NewClaimForwardClient(ctx context.Context, binding db.FederationBinding, cred config.FederationCredential) (*ClaimHubClient, config.FederationCredential, error) {
	return newClaimForwardClientWithTimeout(ctx, binding, cred, defaultClaimHubHTTPTimeout)
}

func newClaimForwardClientWithTimeout(ctx context.Context, binding db.FederationBinding, cred config.FederationCredential, timeout time.Duration) (*ClaimHubClient, config.FederationCredential, error) {
	if cred.RelayEnrollmentPending {
		return nil, config.FederationCredential{}, api.NewError(http.StatusServiceUnavailable, "federation_offline", "relay enrollment pending", "finish bridge enrollment before forwarding claims", nil)
	}
	if cred.ProviderAuthorizationPending() {
		return nil, config.FederationCredential{}, api.NewError(http.StatusServiceUnavailable, "federation_offline", "federation provider authorization pending", "wait for provider authorization before forwarding requests", nil)
	}
	if strings.TrimSpace(cred.Token) == "" {
		return nil, config.FederationCredential{}, api.NewError(http.StatusServiceUnavailable, "federation_offline", "federation claim credentials are unavailable", "", nil)
	}
	cred = config.FederationTransportCredential(
		binding.HubURL, binding.HubProjectID, binding.AllowInsecure, cred,
	)
	client, err := newClaimHubClientWithTimeout(ctx, cred.HubURL, cred.Token, cred.AllowInsecure, cred.Signing, timeout)
	if err != nil {
		return nil, config.FederationCredential{}, api.NewError(http.StatusServiceUnavailable, "federation_offline", err.Error(), "", nil)
	}
	return client, cred, nil
}

func forwardedClaimRequest(body api.ClaimActionBody, principal db.ClaimPrincipal) api.ClaimActionBody {
	body.Holder = principal.Holder
	body.ClientKind = principal.ClientKind
	body.ClaimKind = claimKindOrDefault(body.ClaimKind)
	body.Purpose = strings.TrimSpace(body.Purpose)
	body.Reason = strings.TrimSpace(body.Reason)
	return body
}

func applyForwardedClaimAction(
	ctx context.Context,
	store db.Storage,
	projectID int64,
	ref string,
	resp api.ClaimActionResponseBody,
	held bool,
) error {
	if resp.Pending {
		return nil
	}
	lease := resp.Lease
	if lease == nil {
		lease = resp.Claim
	}
	issueRef := ref
	if lease != nil && lease.IssueUID != "" {
		issueRef = lease.IssueUID
	}
	return store.ApplyClaimStatus(ctx, projectID, issueRef, db.ClaimStatus{
		Held:   held && lease != nil,
		Holder: claimPrincipalFromAPI(resp.Holder),
		Claim:  issueClaimFromAPI(lease),
		HubNow: claimHubNow(lease),
	})
}

func claimStatusFromAPI(resp api.ClaimStatusBody) db.ClaimStatus {
	lease := resp.Lease
	if lease == nil {
		lease = resp.Claim
	}
	return db.ClaimStatus{
		Held:   resp.Held,
		Holder: claimPrincipalFromAPI(resp.Holder),
		Claim:  issueClaimFromAPI(lease),
		HubNow: resp.HubNow,
	}
}

func claimPrincipalFromAPI(p api.ClaimPrincipalOut) db.ClaimPrincipal {
	return db.ClaimPrincipal{
		HolderInstanceUID: p.HolderInstanceUID,
		Holder:            p.Holder,
		ClientKind:        p.ClientKind,
	}
}

func issueClaimFromAPI(claim *api.IssueClaimOut) *db.IssueClaim {
	if claim == nil {
		return nil
	}
	out := &db.IssueClaim{
		ClaimUID:          claim.ClaimUID,
		ProjectID:         claim.ProjectID,
		IssueUID:          claim.IssueUID,
		Holder:            claim.Holder,
		HolderInstanceUID: claim.HolderInstanceUID,
		ClientKind:        claim.ClientKind,
		Purpose:           claim.Purpose,
		ClaimKind:         claim.ClaimKind,
		AcquiredAt:        claim.AcquiredAt,
		ExpiresAt:         claim.ExpiresAt,
		ReleasedAt:        claim.ReleasedAt,
		ReleaseReason:     claim.ReleaseReason,
		Revision:          claim.Revision,
		UpdatedAt:         claim.UpdatedAt,
	}
	return out
}

func claimHubNow(claim *api.IssueClaimOut) time.Time {
	if claim != nil && !claim.UpdatedAt.IsZero() {
		return claim.UpdatedAt
	}
	return time.Now().UTC()
}

// ClaimForwardError maps a failed hub claim request to an API error.
func ClaimForwardError(err error) error {
	if busy := httpd.ForwardedHubBusy(err); busy != nil {
		return busy
	}
	if statusErr, ok := errors.AsType[*ClaimHubStatusError](err); ok {
		if statusErr.StatusCode == http.StatusUnauthorized || (statusErr.StatusCode == http.StatusForbidden && HubStatusErrorCode(statusErr) == "auth_invalid") {
			return httpd.FederationBridgeHubRejection(statusErr.StatusCode)
		}
		if statusErr.StatusCode == http.StatusServiceUnavailable && HubStatusErrorCode(statusErr) == "federation_offline" {
			return api.NewError(http.StatusServiceUnavailable, "federation_offline", statusErr.Error(), "", nil)
		}
		return api.NewError(statusErr.StatusCode, "hub_claim_failed", statusErr.Error(), "", nil)
	}
	return api.NewError(http.StatusServiceUnavailable, "federation_offline", err.Error(), "", nil)
}

func isTransportClaimError(err error) bool {
	if httpd.ForwardedHubBusy(err) != nil {
		return false
	}
	var statusErr *ClaimHubStatusError
	return !errors.As(err, &statusErr)
}

// IsAmbiguousClaimError reports errors where a transmitted claim request may
// still have committed on the hub, including transport drops, upstream relay
// post-commit errors (such as claim_pending, federation_pull_failed, any error
// carrying data.sent=true or data.pending=true, or internal_error), and
// reverse-proxy gateway 5xx responses without a Kata error envelope.
// Pre-transmission refusals (federation_offline with sent!=true,
// access_unavailable, admission/busy) and definitive 4xx conflicts return false.
func IsAmbiguousClaimError(err error) bool {
	if httpd.ForwardedHubBusy(err) != nil {
		return false
	}
	if isTransportClaimError(err) {
		return true
	}
	statusErr, ok := errors.AsType[*ClaimHubStatusError](err)
	if !ok || statusErr == nil {
		return false
	}
	var env api.ErrorEnvelope
	if json.Unmarshal([]byte(statusErr.Body), &env) == nil && env.Error.Data != nil {
		if sent, ok := env.Error.Data["sent"].(bool); ok && sent {
			return true
		}
		if pending, ok := env.Error.Data["pending"].(bool); ok && pending {
			return true
		}
	}
	code := HubStatusErrorCode(statusErr)
	if code == api.CodeClaimPending || code == "federation_pull_failed" {
		return true
	}
	if statusErr.StatusCode >= http.StatusInternalServerError && statusErr.StatusCode < 600 {
		return code != "federation_offline" && code != "access_unavailable"
	}
	return false
}

// IsDefinitiveClaimRejection reports 4xx hub rejections (excluding 429 busy)
// that definitively resolve a claim attempt and allow clearing a saved retry
// identifier. Transient 5xx refusals (federation_offline, access_unavailable,
// server_busy) and transport errors do not clear an earlier pending attempt.
func IsDefinitiveClaimRejection(err error) bool {
	if IsAmbiguousClaimError(err) || httpd.ForwardedHubBusy(err) != nil {
		return false
	}
	statusErr, ok := errors.AsType[*ClaimHubStatusError](err)
	if !ok || statusErr == nil {
		return false
	}
	return statusErr.StatusCode >= http.StatusBadRequest && statusErr.StatusCode < http.StatusInternalServerError
}

// ClaimHubClient calls the claim and search routes of a hub.
type ClaimHubClient struct {
	BaseURL      string
	Client       *http.Client
	TransportErr error
}

// SearchShared searches a project on the hub.
func (c *ClaimHubClient) SearchShared(ctx context.Context, projectID int64, p search.HybridParams, limit int) (api.FederationSearchResponseBody, error) {
	if c.TransportErr != nil {
		return api.FederationSearchResponseBody{}, c.TransportErr
	}
	client, err := generated.NewDefaultClient(c.BaseURL, runtime.WithHTTPClient(claimHubDoer{client: c.Client}))
	if err != nil {
		return api.FederationSearchResponseBody{}, err
	}
	count := int64(limit)
	query := &generated.SearchFederationProjectQuery{Q: p.Query, Limit: &count, Label: p.Labels, ExcludeLabel: p.ExcludeLabels}
	if p.Requested == "" || p.Requested == "auto" {
		auto := true
		query.Auto = &auto
	}
	if p.Status != "" {
		status := generated.SearchFederationProjectQueryStatus(p.Status)
		query.Status = &status
	}
	response, err := client.SearchFederationProjectWithResponse(ctx, &generated.SearchFederationProjectRequestOptions{PathParams: &generated.SearchFederationProjectPath{ProjectID: projectID}, Query: query})
	if err != nil {
		return api.FederationSearchResponseBody{}, err
	}
	var body api.FederationSearchResponse
	if err := json.Unmarshal(response.Body, &body.Body); err != nil {
		return api.FederationSearchResponseBody{}, err
	}
	switch body.Body.Mode {
	case "", string(search.ModeLexical), string(search.ModeSemantic), string(search.ModeHybrid):
	default:
		return api.FederationSearchResponseBody{}, fmt.Errorf("unsupported hub search mode %q", body.Body.Mode)
	}
	return body.Body, nil
}

// ClaimHubStatusError is a hub response with an error status.
type ClaimHubStatusError struct {
	Path       string
	StatusCode int
	Body       string
}

func (e *ClaimHubStatusError) Error() string {
	return fmt.Sprintf("hub %s returned %d: %s", e.Path, e.StatusCode, e.Body)
}

// ErrClaimHubTransportUnavailable reports that the spoke cannot connect to its
// hub.
var ErrClaimHubTransportUnavailable = errors.New("claim hub transport unavailable")

func newClaimHubClient(
	ctx context.Context,
	baseURL, token string,
	allowInsecure bool,
	signing *signingpolicy.Source,
) (*ClaimHubClient, error) {
	return newClaimHubClientWithTimeout(ctx, baseURL, token, allowInsecure, signing, defaultClaimHubHTTPTimeout)
}

func newClaimHubClientWithTimeout(
	ctx context.Context,
	baseURL, token string,
	allowInsecure bool,
	signing *signingpolicy.Source,
	timeout time.Duration,
) (*ClaimHubClient, error) {
	httpClient, err := newClaimHubHTTPClient(ctx, baseURL, timeout)
	if err != nil {
		if errors.Is(err, ErrClaimHubTransportUnavailable) {
			return &ClaimHubClient{
				BaseURL:      strings.TrimRight(baseURL, "/"),
				Client:       &http.Client{Timeout: timeout},
				TransportErr: err,
			}, nil
		}
		return nil, err
	}
	if err := configureClaimHubBearerClient(httpClient, baseURL, token, allowInsecure); err != nil {
		return nil, err
	}
	if signing != nil {
		if err := federationsigning.ConfigureClient(httpClient, baseURL, token, *signing); err != nil {
			return nil, err
		}
	}
	httpd.ObserveHubBusy(httpClient)
	return &ClaimHubClient{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Client:  httpClient,
	}, nil
}

// configureClaimHubBearerClient pins the hub's own token to the hub origin.
// This is a hub client, never the local daemon: the local daemon's global
// token must never reach it.
func configureClaimHubBearerClient(c *http.Client, baseURL, token string, allowInsecure bool) error {
	policy := config.BearerPolicy{AllowInsecurePlaintext: allowInsecure}
	if !allowInsecure {
		policy.TrustPrivateNetwork = config.ResolvedBearerTrustPrivateNetwork()
	}
	return policy.ConfigureClient(c, baseURL, token)
}

var claimHubTransportForTest func(baseURL string) http.RoundTripper

func newClaimHubHTTPClient(ctx context.Context, baseURL string, timeout time.Duration) (*http.Client, error) {
	if !strings.HasPrefix(baseURL, "http://kata.invalid") {
		if fn := claimHubTransportForTest; fn != nil {
			if tr := fn(baseURL); tr != nil {
				return &http.Client{Transport: tr, Timeout: timeout}, nil
			}
		}
		return &http.Client{Transport: httpurl.TransportFor(baseURL), Timeout: httpurl.TimeoutFor(baseURL, timeout)}, nil
	}
	ns, err := daemonruntime.NewNamespace()
	if err != nil {
		return nil, err
	}
	recs, err := daemonruntime.ListRuntimeRecords(ns.DataDir)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrClaimHubTransportUnavailable, err)
	}
	for _, rec := range recs {
		if !daemonruntime.RuntimeProcessAlive(rec) {
			continue
		}
		ep := rec.Endpoint()
		if !ep.IsUnix() {
			continue
		}
		path := ep.Address
		probe := &http.Client{Transport: claimUnixTransport(path), Timeout: time.Second}
		if !claimHubPing(ctx, probe) {
			continue
		}
		return &http.Client{Transport: claimUnixTransport(path), Timeout: timeout}, nil
	}
	return nil, fmt.Errorf("%w: no unix-socket daemon found", ErrClaimHubTransportUnavailable)
}

func claimHubPing(ctx context.Context, client *http.Client) bool {
	apiClient, err := generated.NewDefaultClient("http://kata.invalid", runtime.WithHTTPClient(claimRequestDoer{client}))
	if err != nil {
		return false
	}
	resp, _ := apiClient.PingWithResponse(ctx)
	return resp != nil && resp.StatusCode == http.StatusOK
}

type claimRequestDoer struct{ client *http.Client }

func (d claimRequestDoer) Do(ctx context.Context, req *http.Request) (*http.Response, error) {
	return d.client.Do(req.WithContext(ctx)) //nolint:gosec // G704: this generated ping probes only the discovered local daemon socket.
}

func claimUnixTransport(path string) *http.Transport {
	return &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", path)
	}}
}

// AcquireClaim acquires a claim on the hub.
func (c *ClaimHubClient) AcquireClaim(
	ctx context.Context,
	hubProjectID int64,
	ref string,
	req api.ClaimActionBody,
) (api.ClaimActionResponseBody, error) {
	return c.claimAction(ctx, hubProjectID, ref, "acquire", req)
}

// RenewClaim renews a claim on the hub.
func (c *ClaimHubClient) RenewClaim(
	ctx context.Context,
	hubProjectID int64,
	ref string,
	req api.ClaimActionBody,
) (api.ClaimActionResponseBody, error) {
	return c.claimAction(ctx, hubProjectID, ref, "renew", req)
}

// ReleaseClaim releases a claim on the hub.
func (c *ClaimHubClient) ReleaseClaim(
	ctx context.Context,
	hubProjectID int64,
	ref string,
	req api.ClaimActionBody,
) (api.ClaimActionResponseBody, error) {
	return c.claimAction(ctx, hubProjectID, ref, "release", req)
}

// ClaimIssue assigns and claims an issue on the hub in one request.
func (c *ClaimHubClient) ClaimIssue(
	ctx context.Context,
	hubProjectID int64,
	ref string,
	body api.ClaimRequestBody,
	attemptID string,
) (api.ClaimResponseBody, error) {
	if c.TransportErr != nil {
		return api.ClaimResponseBody{}, c.TransportErr
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return api.ClaimResponseBody{}, err
	}
	endpoint := fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/actions/claim",
		c.BaseURL, hubProjectID, url.PathEscape(ref))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return api.ClaimResponseBody{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if err := selection.EditRequest(ctx, req, c.BaseURL); err != nil {
		return api.ClaimResponseBody{}, err
	}
	if attemptID != "" {
		req.Header.Set(api.ClaimAttemptHeader, attemptID)
	}
	if deadline, ok := ctx.Deadline(); ok {
		remainingMS := max(time.Until(deadline).Milliseconds(), int64(1))
		req.Header.Set(api.RequestTimeoutHeader, strconv.FormatInt(remainingMS, 10))
	}
	if err := AddClaimForwardProjectScope(ctx, req); err != nil {
		return api.ClaimResponseBody{}, err
	}
	resp, err := c.Client.Do(req) //nolint:gosec // the binding's canonical hub origin configures this client and pins its bearer token.
	if err != nil {
		return api.ClaimResponseBody{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return api.ClaimResponseBody{}, err
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return api.ClaimResponseBody{}, &ClaimHubStatusError{
			Path: req.URL.Path, StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(raw)),
		}
	}
	var result api.ClaimResponseBody
	if err := json.Unmarshal(raw, &result); err != nil {
		return api.ClaimResponseBody{}, err
	}
	return result, nil
}

// NonNilEvents upholds the claim response contract that events is a
// required array: it replaces a nil slice with the empty array so the
// response object keeps the invariant outside the daemon's JSON v2 writer,
// including with legacy encoders that render nil slices as null. Call at
// every ClaimResponseBody construction site.
func NonNilEvents(events []db.Event) []db.Event {
	if events == nil {
		return []db.Event{}
	}
	return events
}

// ApplyForwardedAssignmentClaim stores the events that a forwarded claim
// returned and builds the local response.
func ApplyForwardedAssignmentClaim(
	ctx context.Context,
	cfg httpd.Config,
	projectID int64,
	issueUID string,
	forwarded api.ClaimResponseBody,
) (*api.ClaimResponse, error) {
	unlockApply, err := cfg.ForwardedClaims.LockApply(ctx, issueUID)
	if err != nil {
		return nil, err
	}
	defer unlockApply()

	pendingPublish := cfg.ForwardedClaims.TakeUnpublishedIssue(issueUID)
	defer func() {
		cfg.ForwardedClaims.SetUnpublishedIssue(issueUID, pendingPublish)
	}()

	receivedEvents := make([]db.Event, 0, len(forwarded.ReplayEvents)+len(forwarded.Events))
	receivedEvents = append(receivedEvents, forwarded.ReplayEvents...)
	receivedEvents = append(receivedEvents, forwarded.Events...)
	allUIDs := make([]string, 0, len(forwarded.Events))
	for _, event := range forwarded.Events {
		allUIDs = append(allUIDs, event.UID)
	}
	type eventGroup struct {
		projectID int64
		eventUIDs []string
		seenUIDs  map[string]struct{}
	}
	groupsByProject := make(map[int64]*eventGroup)
	groups := make([]*eventGroup, 0, len(receivedEvents))
	projectIDsByUID := make(map[string]int64)
	for _, event := range receivedEvents {
		eventProjectID := projectID
		if event.ProjectUID != "" {
			var known bool
			eventProjectID, known = projectIDsByUID[event.ProjectUID]
			if !known {
				project, err := cfg.DB.ProjectByUID(ctx, event.ProjectUID)
				if err != nil {
					return nil, err
				}
				eventProjectID = project.ID
				projectIDsByUID[event.ProjectUID] = eventProjectID
			}
		}
		group := groupsByProject[eventProjectID]
		if group == nil {
			group = &eventGroup{
				projectID: eventProjectID,
				seenUIDs:  make(map[string]struct{}),
			}
			groupsByProject[eventProjectID] = group
			groups = append(groups, group)
		}
		if _, seen := group.seenUIDs[event.UID]; !seen {
			group.eventUIDs = append(group.eventUIDs, event.UID)
			group.seenUIDs[event.UID] = struct{}{}
		}
		inserted, err := cfg.DB.InsertRemoteEvent(ctx, eventProjectID, remoteEventFromStoredEvent(event))
		if err != nil {
			return nil, err
		}
		if inserted {
			pendingPublish[event.UID] = struct{}{}
		}
	}
	for _, group := range groups {
		if err := feddb.MaterializeFederatedEvents(ctx, cfg.DB, group.projectID, group.eventUIDs); err != nil {
			return nil, err
		}
	}
	storedByUID := make(map[string]db.Event, len(receivedEvents))
	for _, group := range groups {
		stored, err := cfg.DB.EventsByUIDs(ctx, group.projectID, group.eventUIDs)
		if err != nil {
			return nil, err
		}
		publishEvents := make([]db.Event, 0, len(stored))
		for _, event := range stored {
			storedByUID[event.UID] = event
			if _, ok := pendingPublish[event.UID]; ok {
				publishEvents = append(publishEvents, event)
			}
		}
		// Publish each committed event under its envelope project before any
		// response-only issue or projection read can fail.
		cfg.Publish().Events(group.projectID, publishEvents)
		for _, event := range publishEvents {
			delete(pendingPublish, event.UID)
		}
	}
	events := make([]db.Event, 0, len(allUIDs))
	for _, uid := range allUIDs {
		if event, ok := storedByUID[uid]; ok {
			events = append(events, event)
		}
	}
	issue, err := cfg.DB.IssueByUID(ctx, issueUID, db.IncludeDeletedNo)
	if err != nil {
		return nil, err
	}
	// Response events follow the scoped projection contract shared by every
	// mutation response; publishing above stays raw so mirror subscribers and
	// hooks keep the durable form. Remote event rows carry no local issue_id
	// (UIDs are canonical), so resolve the mirrored issues' local IDs first:
	// the scope membership check matches on them and fails closed on rows it
	// cannot anchor.
	if httpd.IssueScopeFromContext(ctx) != nil {
		anchored := make([]db.Event, len(events))
		for i, event := range events {
			anchored[i] = event
			if event.IssueUID == nil {
				continue
			}
			mirrored, err := cfg.DB.IssueByUID(ctx, *event.IssueUID, db.IncludeDeletedYes)
			if err != nil {
				continue
			}
			anchored[i].IssueID = &mirrored.ID
		}
		events = anchored
	}
	responseEvents, _, err := httpd.ScopedMutationEvents(ctx, cfg.DB, events)
	if err != nil {
		return nil, err
	}
	body := forwarded
	body.Issue = issue
	body.Events = NonNilEvents(responseEvents)
	body.ReplayEvents = nil
	body.Event = nil
	if len(responseEvents) > 0 {
		body.Event = &responseEvents[len(responseEvents)-1]
	}
	return &api.ClaimResponse{Body: body}, nil
}

func remoteEventFromStoredEvent(event db.Event) db.RemoteEvent {
	return db.RemoteEvent{
		EventUID:          event.UID,
		OriginInstanceUID: event.OriginInstanceUID,
		ProjectUID:        event.ProjectUID,
		ProjectName:       event.ProjectName,
		IssueUID:          event.IssueUID,
		RelatedIssueUID:   event.RelatedIssueUID,
		Type:              event.Type,
		Actor:             event.Actor,
		HLCPhysicalMS:     event.HLCPhysicalMS,
		HLCCounter:        event.HLCCounter,
		ContentHash:       event.ContentHash,
		Payload:           jsontext.Value(event.Payload),
		CreatedAt:         event.CreatedAt,
	}
}

// ClaimStatus reads an issue's claim from the hub.
func (c *ClaimHubClient) ClaimStatus(ctx context.Context, hubProjectID int64, ref string) (api.ClaimStatusBody, error) {
	if c.TransportErr != nil {
		return api.ClaimStatusBody{}, c.TransportErr
	}
	apiClient, err := generated.NewDefaultClient(c.BaseURL, runtime.WithHTTPClient(claimHubDoer{c.Client, c.BaseURL}))
	if err != nil {
		return api.ClaimStatusBody{}, err
	}
	response, callErr := apiClient.GetIssueLeaseStatusWithResponse(ctx, &generated.GetIssueLeaseStatusRequestOptions{PathParams: &generated.GetIssueLeaseStatusPath{ProjectID: hubProjectID, Ref: ref}})
	var body api.ClaimStatusBody
	if response == nil {
		return body, callErr
	}
	err = json.Unmarshal(response.Body, &body)
	if err == nil {
		normalizeForwardedClaimStatus(&body)
	}
	return body, err
}

func (c *ClaimHubClient) claimAction(
	ctx context.Context,
	hubProjectID int64,
	ref string,
	action string,
	req api.ClaimActionBody,
) (api.ClaimActionResponseBody, error) {
	if c.TransportErr != nil {
		return api.ClaimActionResponseBody{}, c.TransportErr
	}
	apiClient, err := generated.NewDefaultClient(c.BaseURL, runtime.WithHTTPClient(claimHubDoer{c.Client, c.BaseURL}))
	if err != nil {
		return api.ClaimActionResponseBody{}, err
	}
	data, err := json.Marshal(req)
	if err != nil {
		return api.ClaimActionResponseBody{}, err
	}
	var payload generated.ClaimActionBody
	if err := json.Unmarshal(data, &payload); err != nil {
		return api.ClaimActionResponseBody{}, err
	}
	var body api.ClaimActionResponseBody
	switch action {
	case "acquire":
		response, callErr := apiClient.AcquireIssueLeaseWithResponse(ctx, &generated.AcquireIssueLeaseRequestOptions{PathParams: &generated.AcquireIssueLeasePath{ProjectID: hubProjectID, Ref: ref}, Body: &payload})
		if response == nil {
			return body, callErr
		}
		err = json.Unmarshal(response.Body, &body)
	case "renew":
		response, callErr := apiClient.RenewIssueLeaseWithResponse(ctx, &generated.RenewIssueLeaseRequestOptions{PathParams: &generated.RenewIssueLeasePath{ProjectID: hubProjectID, Ref: ref}, Body: &payload})
		if response == nil {
			return body, callErr
		}
		err = json.Unmarshal(response.Body, &body)
	case "release":
		response, callErr := apiClient.ReleaseIssueLeaseWithResponse(ctx, &generated.ReleaseIssueLeaseRequestOptions{PathParams: &generated.ReleaseIssueLeasePath{ProjectID: hubProjectID, Ref: ref}, Body: &payload})
		if response == nil {
			return body, callErr
		}
		err = json.Unmarshal(response.Body, &body)
	default:
		return body, fmt.Errorf("unknown claim action %q", action)
	}
	if err == nil {
		normalizeForwardedClaimActionResponse(&body)
	}
	return body, err
}

func normalizeForwardedClaimActionResponse(body *api.ClaimActionResponseBody) {
	if body.Lease == nil {
		body.Lease = body.Claim
	}
	body.MirrorDeprecatedClaimFields()
}

func normalizeForwardedClaimStatus(body *api.ClaimStatusBody) {
	if body.Lease == nil {
		body.Lease = body.Claim
	}
	body.MirrorDeprecatedClaimFields()
}

// claimHubDoer keeps error bodies bounded while generated operations own requests.
type claimHubDoer struct {
	client *http.Client
	origin string
}

func (d claimHubDoer) Do(ctx context.Context, req *http.Request) (*http.Response, error) {
	req = req.Clone(ctx)
	if err := selection.EditRequest(ctx, req, d.origin); err != nil {
		return nil, err
	}
	if err := AddClaimForwardProjectScope(ctx, req); err != nil {
		return nil, err
	}
	resp, err := d.client.Do(req) //nolint:gosec // G704: generated lease routes use the operator-configured federation hub and its origin-pinned transport.
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096+utf8.UTFMax))
		return nil, &ClaimHubStatusError{Path: req.URL.Path, StatusCode: resp.StatusCode, Body: strings.TrimSpace(textcut.PrefixBytes(string(body), 4096))}
	}
	return resp, nil
}

// AddClaimForwardProjectScope limits a hub request to the caller's projects.
// Native hub and spoke project UIDs identify the same projects. Carry the
// caller's effective project authority, including fixed request limits, so a
// broader transport credential cannot escape it when the spoke is stale.
func AddClaimForwardProjectScope(ctx context.Context, req *http.Request) error {
	decision, _ := ctx.Value(httpd.ProjectAccessContextKey{}).(*httpd.ProjectAccessDecision)
	if decision == nil {
		return nil
	}
	projects := httpd.NarrowProjectUIDs(decision.ProjectUIDs, decision.FixedUIDs)
	if projects == nil {
		return nil
	}
	if len(projects) == 0 {
		return httpd.ProjectAccessDenied()
	}
	limit, err := json.Marshal(projects)
	if err != nil {
		return err
	}
	req.Header.Add(projectscope.Header, string(limit))
	return nil
}

func requireHubClaimBinding(ctx context.Context, store db.Storage, projectID int64) error {
	if _, err := httpd.ActiveProjectByID(ctx, store, projectID); err != nil {
		return err
	}
	binding, err := store.FederationBindingByProject(ctx, projectID)
	if errors.Is(err, db.ErrNotFound) {
		return api.NewError(http.StatusNotFound, "federation_not_found", "project is not a federation hub", "", nil)
	}
	if err != nil {
		return httpd.InternalAPIError(err)
	}
	if !binding.Enabled || binding.Role != db.FederationRoleHub {
		return api.NewError(http.StatusConflict, "federated_read_only", "claim actions must be resolved by the hub project", "", nil)
	}
	return nil
}

func claimKindOrDefault(kind string) string {
	kind = strings.TrimSpace(kind)
	if kind == "" {
		return "hard"
	}
	return kind
}

func ttlDuration(seconds int64) time.Duration {
	if seconds <= 0 {
		return 0
	}
	return time.Duration(seconds) * time.Second
}

// StoreAPIError maps a claim failure in the store to an API error.
func StoreAPIError(err error) error {
	switch {
	case errors.Is(err, db.ErrTransactionFinalizationFailed):
		return httpd.InternalAPIError(err)
	case errors.Is(err, httpd.ErrHostAccessDenied):
		return httpd.FederationCredentialDenied()
	case errors.Is(err, db.ErrClaimDenied):
		return api.NewError(http.StatusConflict, "claim_denied", err.Error(), "", nil)
	case errors.Is(err, db.ErrClaimRequired):
		return api.NewError(http.StatusConflict, "claim_required", err.Error(), "", nil)
	case errors.Is(err, db.ErrClaimNotHeld):
		return api.NewError(http.StatusConflict, "claim_not_held", err.Error(), "", nil)
	case errors.Is(err, db.ErrClaimExpired):
		return api.NewError(http.StatusConflict, "claim_expired", err.Error(), "", nil)
	case errors.Is(err, db.ErrClaimValidation):
		return api.NewError(http.StatusBadRequest, "validation", err.Error(), "", nil)
	case errors.Is(err, db.ErrNotFound):
		return api.NewError(http.StatusNotFound, "issue_not_found", "issue not found", "", nil)
	default:
		return httpd.InternalAPIError(err)
	}
}

func claimResultBody(result db.LeaseResult) api.ClaimActionResponseBody {
	body := api.ClaimActionResponseBody{
		Granted: result.Granted,
		Holder:  claimPrincipalOut(result.Holder),
		Lease:   issueClaimOut(result.Claim),
		Event:   result.Event,
	}
	body.MirrorDeprecatedClaimFields()
	return body
}

func claimStatusBody(status db.ClaimStatus) api.ClaimStatusBody {
	body := api.ClaimStatusBody{
		Held:   status.Held,
		Holder: claimPrincipalOut(status.Holder),
		Lease:  issueClaimOut(status.Claim),
		HubNow: status.HubNow,
	}
	body.MirrorDeprecatedClaimFields()
	return body
}

const showClaimStatusRetryAfter = time.Minute

// showClaimStatusRefreshTimeout is a var so tests can exercise the budget without waiting it out.
var showClaimStatusRefreshTimeout = 500 * time.Millisecond

// ShowIssueClaimRelevant reports whether issues in the project can have
// federation claims.
func ShowIssueClaimRelevant(ctx context.Context, store db.Storage, projectID int64) (bool, error) {
	binding, err := store.FederationBindingByProject(ctx, projectID)
	if errors.Is(err, db.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return binding.Enabled && (binding.Role == db.FederationRoleHub || binding.Role == db.FederationRoleSpoke), nil
}

// RefreshShowClaimStatus updates the cached claim of an issue from the hub
// within a short time limit. A slow hub is not an error.
func RefreshShowClaimStatus(ctx context.Context, cfg httpd.Config, issue db.Issue) (*time.Time, string, error) {
	// Leave time to persist a failed remote attempt, but never let optional
	// cache writes wait indefinitely behind another local writer.
	refreshCtx, cancel := context.WithTimeout(ctx, showClaimStatusRefreshTimeout+100*time.Millisecond)
	defer cancel()
	hubNow, actor, err := refreshShowClaimStatusWithinBudget(refreshCtx, cfg, issue)
	if ctx.Err() != nil {
		return nil, "", httpd.InternalAPIError(ctx.Err())
	}
	if errors.Is(err, federationcoord.ErrBusy) ||
		(refreshCtx.Err() != nil && showClaimStatusContextError(err)) {
		return hubNow, actor, nil
	}
	if err != nil {
		return nil, "", StoreAPIError(err)
	}
	return hubNow, actor, nil
}

// Joined errors can carry failed rollback or authorization finalization.
// Only a chain ending in cancellation is safe to treat as optional expiry.
func showClaimStatusContextError(err error) bool {
	for err != nil {
		if err == context.Canceled || err == context.DeadlineExceeded {
			return true
		}
		err = errors.Unwrap(err)
	}
	return false
}

func refreshShowClaimStatusWithinBudget(ctx context.Context, cfg httpd.Config, issue db.Issue) (*time.Time, string, error) {
	finishTransport, err := federationcoord.TryBeginSync(ctx,
		federationcoord.Key(cfg.DB.InstanceUID(), issue.ProjectID), cfg.DB, issue.ProjectID)
	if err != nil {
		return nil, "", err
	}
	defer finishTransport()

	binding, err := cfg.DB.FederationBindingByProject(ctx, issue.ProjectID)
	if errors.Is(err, db.ErrNotFound) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	if !binding.Enabled || binding.Role != db.FederationRoleSpoke {
		if binding.Enabled && binding.Role == db.FederationRoleHub {
			// Display reads must not compete with federation pushes for the
			// writer lock. The sweeper and explicit status endpoint persist expiry.
			status, err := cfg.DB.ClaimStatusReadOnly(ctx, issue.ProjectID, issue.UID, time.Now().UTC())
			if err != nil {
				return nil, "", err
			}
			hubNow := status.HubNow
			if hubNow.IsZero() {
				return nil, "", nil
			}
			return &hubNow, "", nil
		}
		return nil, "", nil
	}
	now := time.Now().UTC()
	if skip, err := skipRecentShowClaimStatusError(ctx, cfg.DB, issue, now); err != nil {
		return nil, "", err
	} else if skip {
		return nil, "", nil
	}
	remoteCtx, cancelRemote := context.WithTimeout(ctx, showClaimStatusRefreshTimeout)
	remote, cred, err := showClaimForwardClient(remoteCtx, cfg, binding)
	if err != nil {
		budgetErr := remoteCtx.Err()
		cancelRemote()
		if budgetErr != nil && showClaimStatusContextError(err) {
			return nil, "", markShowClaimStatusRefreshFailure(ctx, cfg.DB, issue, 0,
				fmt.Sprintf("status refresh transport: %s", budgetErr.Error()), now)
		}
		if isOfflineClaimRefreshError(err) {
			return nil, "", nil
		}
		return nil, "", err
	}
	resp, err := remote.ClaimStatus(remoteCtx, cred.HubProjectID, issue.UID)
	cancelRemote()
	if err != nil {
		if statusErr, ok := errors.AsType[*ClaimHubStatusError](err); ok {
			return nil, "", markShowClaimStatusError(ctx, cfg.DB, issue, statusErr, now)
		}
		return nil, "", markShowClaimStatusRefreshFailure(ctx, cfg.DB, issue, 0,
			fmt.Sprintf("status refresh transport: %s", err.Error()), now)
	}
	actor := ""
	if binding.PushEnabled {
		actor = resp.TimedClaimActor
	}
	resp, err = remapCachedClaimStatus(ctx, cfg.DB, binding.ProjectID, issue.UID, resp)
	if err != nil {
		return nil, actor, err
	}
	if err := cfg.DB.ApplyClaimStatus(ctx, binding.ProjectID, issue.UID, claimStatusFromAPI(resp)); err != nil {
		return nil, actor, err
	}
	var hubNow *time.Time
	if !resp.HubNow.IsZero() {
		hubNow = &resp.HubNow
	}
	if err := cfg.DB.ClearClaimStatusRefreshError(ctx, issue.ProjectID, issue.UID); err != nil {
		// The cache already holds the hub's status, so its clock must survive an
		// expired budget; a leftover marker only delays the next optional refresh.
		if ctx.Err() != nil && showClaimStatusContextError(err) {
			return hubNow, actor, nil
		}
		return nil, "", err
	}
	return hubNow, actor, nil
}

func skipRecentShowClaimStatusError(ctx context.Context, store db.Storage, issue db.Issue, now time.Time) (bool, error) {
	statusErr, err := store.ClaimStatusRefreshError(ctx, issue.ProjectID, issue.UID)
	if err == nil && now.Sub(statusErr.LastAttemptAt.UTC()) < showClaimStatusRetryAfter {
		return true, nil
	}
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return false, err
	}
	return false, nil
}

func markShowClaimStatusError(
	ctx context.Context,
	store db.Storage,
	issue db.Issue,
	statusErr *ClaimHubStatusError,
	now time.Time,
) error {
	msg := fmt.Sprintf("status refresh %s: %s", http.StatusText(statusErr.StatusCode), statusErr.Error())
	return markShowClaimStatusRefreshFailure(ctx, store, issue, statusErr.StatusCode, msg, now)
}

func markShowClaimStatusRefreshFailure(
	ctx context.Context,
	store db.Storage,
	issue db.Issue,
	statusCode int,
	msg string,
	now time.Time,
) error {
	return store.MarkClaimStatusRefreshError(ctx, issue.ProjectID, issue.UID, statusCode, msg, now)
}

// HydrateClaimOutForIssue adds the issue's claim and pending claims to a
// response.
func HydrateClaimOutForIssue(ctx context.Context, cfg httpd.Config, issue db.Issue, out *api.ShowIssueResponse) error {
	now := time.Now().UTC()
	status, err := cfg.DB.ClaimStatusReadOnly(ctx, issue.ProjectID, issue.UID, now)
	if err != nil {
		return httpd.InternalAPIError(err)
	}
	pending, err := cfg.DB.ListPendingClaimRequestsForIssue(ctx, issue.ProjectID, issue.UID, 0)
	if err != nil {
		return httpd.InternalAPIError(err)
	}
	out.Body.Lease = issueClaimOut(status.Claim)
	if len(pending) > 0 {
		out.Body.PendingLeases = pendingClaimOuts(pending)
	}
	if out.Body.Lease != nil || len(pending) > 0 {
		hubNow := status.HubNow
		if hubNow.IsZero() {
			hubNow = now
		}
		out.Body.LeaseHubNow = &hubNow
	}
	return nil
}

func pendingClaimOuts(pending []db.PendingClaimRequest) []api.PendingClaimOut {
	out := make([]api.PendingClaimOut, 0, len(pending))
	for _, req := range pending {
		out = append(out, api.PendingClaimOut{
			RequestUID:        req.RequestUID,
			Holder:            req.Holder,
			HolderInstanceUID: req.HolderInstanceUID,
			ClientKind:        req.ClientKind,
			ClaimKind:         req.ClaimKind,
			TTLSeconds:        req.TTLSeconds,
			Purpose:           req.Purpose,
			RequestedAt:       req.RequestedAt,
			LastAttemptAt:     req.LastAttemptAt,
			LastError:         req.LastError,
		})
	}
	return out
}

func claimPrincipalOut(p db.ClaimPrincipal) api.ClaimPrincipalOut {
	return api.ClaimPrincipalOut{
		HolderInstanceUID: p.HolderInstanceUID,
		Holder:            p.Holder,
		ClientKind:        p.ClientKind,
	}
}

func issueClaimOut(claim *db.IssueClaim) *api.IssueClaimOut {
	if claim == nil {
		return nil
	}
	return &api.IssueClaimOut{
		ClaimUID:          claim.ClaimUID,
		ProjectID:         claim.ProjectID,
		IssueUID:          claim.IssueUID,
		Holder:            claim.Holder,
		HolderInstanceUID: claim.HolderInstanceUID,
		ClientKind:        claim.ClientKind,
		Purpose:           claim.Purpose,
		ClaimKind:         claim.ClaimKind,
		AcquiredAt:        claim.AcquiredAt,
		ExpiresAt:         claim.ExpiresAt,
		ReleasedAt:        claim.ReleasedAt,
		ReleaseReason:     claim.ReleaseReason,
		Revision:          claim.Revision,
		UpdatedAt:         claim.UpdatedAt,
	}
}

// ForwardClient uses the hub's pinned credentials and project scope.
func (c *ClaimHubClient) ForwardClient() (*generated.Client, error) {
	if c.TransportErr != nil {
		return nil, c.TransportErr
	}
	return generated.NewDefaultClient(c.BaseURL, runtime.WithHTTPClient(claimHubDoer{c.Client, c.BaseURL}))
}
