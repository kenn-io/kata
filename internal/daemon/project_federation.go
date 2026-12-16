package daemon

import (
	"context"
	"strings"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federationsigning"
)

// bridgeStateFacts are the recorded facts that decide a negotiated bridge's
// connection state. Credential is nil when the credential metadata was not
// read or could not be used, in which case only durable and sync facts decide.
type bridgeStateFacts struct {
	Revoked         bool
	Paused          bool
	Failing         bool
	SigningRejected bool
	Credential      *bridgeCredentialFacts
}

// bridgeCredentialFacts are the credential facts the bridge state needs. It
// carries no token, URL or account.
type bridgeCredentialFacts struct {
	EnrollmentPending bool
	// Usable is true when a credential with a token exists and is not being
	// left.
	Usable bool
}

// syncFailing reports whether the newest recorded error is newer than the
// newest recorded success, so a never-succeeded binding with an error fails.
func syncFailing(lastSuccess, lastErrorAt *time.Time) bool {
	return lastErrorAt != nil && (lastSuccess == nil || lastErrorAt.After(*lastSuccess))
}

// syncSigningRejected reports whether a failing sync was a hub signing
// rejection. The error text is only inspected, never returned.
func syncSigningRejected(failing bool, lastError *string) bool {
	return failing && lastError != nil && strings.HasPrefix(*lastError, federationsigning.ErrHubRejected.Error())
}

// bridgeConnectionState decides a negotiated bridge's recorded connection
// state. Both the bridge status route and the project federation summary use
// it so their precedence cannot drift: revoked, enrollment pending, paused,
// signing rejected, offline, connected. Without credential facts the state is
// unknown unless a durable or sync fact decides it.
func bridgeConnectionState(f bridgeStateFacts) string {
	switch {
	case f.Revoked:
		return api.ProjectFederationStateRevoked
	case f.Credential != nil && f.Credential.EnrollmentPending:
		return api.ProjectFederationStateEnrollmentPending
	case f.Paused:
		return api.ProjectFederationStatePaused
	case f.SigningRejected:
		return api.ProjectFederationStateSigningRejected
	case f.Failing || (f.Credential != nil && !f.Credential.Usable):
		return api.ProjectFederationStateOffline
	case f.Credential == nil:
		return api.ProjectFederationStateUnknown
	default:
		return api.ProjectFederationStateConnected
	}
}

// projectFederationSummaries builds the federation summary for exactly the
// projects given, which the caller already selected under the request's
// project authorization. Bindings and sync rows for any other project are
// dropped before anything is derived. It reads only local state: no upstream
// call, no helper execution and no writes.
//
// Credential-derived fields (the catalog name and upstream project name, and a
// retained pending enrollment) need a diagnostic owner and are withheld under a
// mounted host controller. Credential read failures degrade fields to unknown
// instead of failing the list.
func projectFederationSummaries(
	ctx context.Context, cfg ServerConfig, projects []db.Project,
) (map[int64]api.ProjectFederationSummaryOut, error) {
	if len(projects) == 0 {
		return nil, nil
	}
	bindings, err := cfg.DB.ListFederationBindings(ctx)
	if err != nil {
		return nil, err
	}
	syncStatuses, err := cfg.DB.BatchFederationSyncStatuses(ctx)
	if err != nil {
		return nil, err
	}
	bindingByProject := make(map[int64]db.FederationBinding, len(bindings))
	for _, binding := range bindings {
		bindingByProject[binding.ProjectID] = binding
	}
	builder := projectFederationBuilder{
		owner:        projectDiagnosticOwnerAuthority(ctx) && !hostAccessGoverns(ctx),
		instanceUID:  cfg.DB.InstanceUID(),
		syncStatuses: syncStatuses,
	}
	if builder.owner {
		builder.credentials, builder.credentialErr = projectCredentialRecords(ctx, cfg.federationCredentialStore(), projects, bindingByProject)
	}
	out := make(map[int64]api.ProjectFederationSummaryOut, len(projects))
	for _, project := range projects {
		binding, bound := bindingByProject[project.ID]
		if !bound {
			out[project.ID] = builder.unbound(project)
			continue
		}
		out[project.ID] = builder.bound(project, binding)
	}
	return out, nil
}

type projectFederationBuilder struct {
	owner         bool
	instanceUID   string
	credentials   map[string]config.FederationCredentialRecord
	credentialErr error
	syncStatuses  map[int64]db.FederationSyncStatus
}

// The daemon reads one redacted snapshot, including retained enrollments.
// Embedded stores without that capability can only supply credentials for
// bound spokes. A failed lookup leaves just that spoke's catalog unknown.
func projectCredentialRecords(ctx context.Context, store config.FederationCredentialStore, projects []db.Project, bindings map[int64]db.FederationBinding) (map[string]config.FederationCredentialRecord, error) {
	if reader, ok := store.(config.FederationCredentialRecordReader); ok {
		return reader.FederationCredentialRecords(ctx)
	}
	records := make(map[string]config.FederationCredentialRecord)
	for _, project := range projects {
		if bindings[project.ID].Role != db.FederationRoleSpoke {
			continue
		}
		credential, found, err := store.FederationCredential(ctx, project.UID)
		if err == nil && found {
			records[project.UID] = credential.Record()
		}
	}
	return records, nil
}

// unbound summarizes a project with no federation binding. Only a diagnostic
// owner can see a retained pending enrollment for it.
func (b projectFederationBuilder) unbound(project db.Project) api.ProjectFederationSummaryOut {
	summary := api.ProjectFederationSummaryOut{
		Role:            api.ProjectFederationRoleStandalone,
		ConnectionState: api.ProjectFederationStateUnconfigured,
	}
	if !b.owner {
		return summary
	}
	credential, found := b.credentials[project.UID]
	switch {
	case b.credentialErr != nil:
		summary.ConnectionState = api.ProjectFederationStateUnknown
	case found && credential.EnrollmentPending && credential.SpokeProjectName == project.Name:
		summary.ConnectionState = api.ProjectFederationStateEnrollmentPending
	}
	return summary
}

func (b projectFederationBuilder) bound(project db.Project, binding db.FederationBinding) api.ProjectFederationSummaryOut {
	syncStatus := b.syncStatuses[project.ID]
	lastSuccess := latestTime(binding.LastSyncAt, syncStatus.LastPullSuccessAt, syncStatus.LastPushSuccessAt)
	summary := api.ProjectFederationSummaryOut{LastSuccessfulSyncAt: lastSuccess}
	if binding.Role == db.FederationRoleHub {
		summary.Role = api.ProjectFederationRoleRoot
		summary.RootAuthorityUID = b.instanceUID
		summary.ConnectionState = api.ProjectFederationStateEnabled
		if !binding.Enabled {
			summary.ConnectionState = api.ProjectFederationStatePaused
		}
		return summary
	}

	summary.Role = api.ProjectFederationRoleLeaf
	upstream := api.ProjectFederationUpstreamOut{ProjectUID: binding.HubProjectUID}
	if relay := binding.RelayConfig; relay != nil {
		if relay.ServeDownstream {
			summary.Role = api.ProjectFederationRoleRelay
		}
		summary.RootAuthorityUID = relay.AuthorityUID
		upstream.InstanceUID = relay.UpstreamInstanceUID
	}

	var credential *config.FederationCredentialRecord
	upstream.Catalog = api.ProjectFederationCatalogOut{Status: api.ProjectFederationCatalogWithheld}
	if b.owner {
		upstream.Catalog = api.ProjectFederationCatalogOut{Status: api.ProjectFederationCatalogUnknown}
		credential = b.matchingCredential(project, binding)
		if credential != nil {
			upstream.ProjectName = credential.HubProjectName
			if credential.HubCatalog != "" {
				upstream.Catalog = api.ProjectFederationCatalogOut{
					Status: api.ProjectFederationCatalogKnown, Name: credential.HubCatalog,
				}
			} else {
				upstream.Catalog = api.ProjectFederationCatalogOut{Status: api.ProjectFederationCatalogUnconfigured}
			}
		}
	}
	summary.Upstream = &upstream

	failing := syncFailing(lastSuccess, syncStatus.LastErrorAt)
	if binding.RelayConfig != nil {
		facts := bridgeStateFacts{
			Revoked:         binding.RelayConfig.UpstreamRevoked,
			Paused:          !binding.Enabled,
			Failing:         failing,
			SigningRejected: syncSigningRejected(failing, syncStatus.LastError),
		}
		if credential != nil {
			facts.Credential = &bridgeCredentialFacts{
				EnrollmentPending: credential.EnrollmentPending,
				Usable:            credential.TokenPresent && !credential.LeavePending,
			}
		}
		summary.ConnectionState = bridgeConnectionState(facts)
		return summary
	}
	if credential != nil && pendingNativeEnrollment(project, binding, *credential) {
		// A retained bridge enrollment is replacing this native binding: report
		// the pending setup, not the old native connection.
		summary.ConnectionState = api.ProjectFederationStateEnrollmentPending
		return summary
	}
	summary.ConnectionState = nativeConnectionState(binding, lastSuccess, failing)
	return summary
}

// pendingNativeEnrollment mirrors the bridge status route: a retained pending
// enrollment belongs to a native spoke binding only when it names this project
// and the binding's hub and bound account.
func pendingNativeEnrollment(project db.Project, binding db.FederationBinding, credential config.FederationCredentialRecord) bool {
	return credential.EnrollmentPending && credential.SpokeProjectName == project.Name &&
		binding.Role == db.FederationRoleSpoke && credential.Actor == binding.Actor
}

// nativeConnectionState is the recorded state of a native (non-negotiated)
// spoke. A missing token alone does not mean offline: a tokenless native join
// is valid.
func nativeConnectionState(binding db.FederationBinding, lastSuccess *time.Time, failing bool) string {
	switch {
	case !binding.Enabled:
		return api.ProjectFederationStatePaused
	case failing:
		return api.ProjectFederationStateOffline
	case lastSuccess != nil:
		return api.ProjectFederationStateConnected
	default:
		return api.ProjectFederationStateUnknown
	}
}

// matchingCredential returns the project's credential only when it was read
// and belongs to this binding. A missing, unreadable, conflicting or stale
// credential yields nil so nothing is inferred from it.
func (b projectFederationBuilder) matchingCredential(project db.Project, binding db.FederationBinding) *config.FederationCredentialRecord {
	credential, found := b.credentials[project.UID]
	if b.credentialErr != nil || !found {
		return nil
	}
	if credential.HubProjectID != binding.HubProjectID ||
		strings.TrimRight(credential.HubURL, "/") != strings.TrimRight(binding.HubURL, "/") {
		return nil
	}
	return &credential
}
