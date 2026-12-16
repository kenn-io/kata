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
	Succeeded       bool
	SigningRejected bool
	Credential      *config.FederationCredentialRecord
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
	case f.Failing || (f.Credential != nil && (!f.Credential.TokenPresent || f.Credential.LeavePending || f.Credential.ProviderAuthorizationPending)):
		return api.ProjectFederationStateOffline
	case f.Credential == nil && !f.Succeeded:
		return api.ProjectFederationStateUnknown
	default:
		return api.ProjectFederationStateConnected
	}
}

// projectFederationSummaries builds the federation summary for exactly the
// projects given, which the caller already selected under the request's
// project authorization. Both database queries use the selected local IDs.
// No upstream call, helper execution or write is needed.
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
	ids := make([]int64, len(projects))
	for i, project := range projects {
		ids[i] = project.ID
	}
	bindings, err := cfg.DB.BatchFederationBindings(ctx, ids)
	if err != nil {
		return nil, err
	}
	syncStatuses, err := cfg.DB.BatchFederationSyncStatuses(ctx, ids)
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
	var fallback config.FederationCredentialStore
	if builder.owner {
		store := cfg.federationCredentialStore()
		if reader, ok := store.(config.FederationCredentialRecordReader); ok {
			builder.credentials, builder.credentialErr = reader.FederationCredentialRecords(ctx)
			builder.reservations = make(map[string]config.FederationCredentialRecord)
			for _, record := range builder.credentials {
				if record.ProviderEnrollment && record.ProviderLocalProjectUID != "" {
					builder.reservations[record.ProviderLocalProjectUID] = record
				}
			}
		} else {
			fallback = store
		}
	}
	out := make(map[int64]api.ProjectFederationSummaryOut, len(projects))
	for _, project := range projects {
		binding, bound := bindingByProject[project.ID]
		if !bound {
			out[project.ID] = builder.unbound(project)
			continue
		}
		// Embedded stores without snapshots can only look up bound spokes.
		row := builder
		if fallback != nil && binding.Role == db.FederationRoleSpoke {
			credential, found, err := fallback.FederationCredential(ctx, project.UID)
			row.credentialErr = err
			if err == nil && found {
				row.credentials = map[string]config.FederationCredentialRecord{project.UID: credential.Record()}
			}
		}
		out[project.ID] = row.bound(project, binding)
	}
	return out, nil
}

type projectFederationBuilder struct {
	owner         bool
	instanceUID   string
	credentials   map[string]config.FederationCredentialRecord
	reservations  map[string]config.FederationCredentialRecord
	credentialErr error
	syncStatuses  map[int64]db.FederationSyncStatus
}

// unbound summarizes a project with no federation binding. Only a diagnostic
// owner can see a retained pending enrollment for it.
func (b projectFederationBuilder) unbound(project db.Project) api.ProjectFederationSummaryOut {
	summary := api.ProjectFederationSummaryOut{
		Role:            api.ProjectFederationRoleStandalone,
		ConnectionState: api.ProjectFederationStateUnconfigured,
	}
	if !b.owner || b.credentialErr != nil {
		return summary
	}
	credential, found := b.credentials[project.UID]
	if !found {
		credential = b.reservations[project.UID]
	}
	if credential.ProviderEnrollment || pendingRelayEnrollment(project, credential) {
		summary.ConnectionState = api.ProjectFederationStateEnrollmentPending
		summary.Upstream = recordedUpstream(credential)
	}
	return summary
}

func recordedUpstream(credential config.FederationCredentialRecord) *api.ProjectFederationUpstreamOut {
	catalog := api.ProjectFederationCatalogOut{Status: api.ProjectFederationCatalogUnconfigured}
	if credential.HubCatalog != "" {
		catalog.Status, catalog.Name = api.ProjectFederationCatalogKnown, credential.HubCatalog
	}
	return &api.ProjectFederationUpstreamOut{Catalog: catalog, ProjectName: credential.HubProjectName}
}

func (b projectFederationBuilder) bound(project db.Project, binding db.FederationBinding) api.ProjectFederationSummaryOut {
	syncStatus := b.syncStatuses[project.ID]
	lastSuccess := latestTime(binding.LastSyncAt, syncStatus.LastPullSuccessAt, syncStatus.LastPushSuccessAt)
	summary := api.ProjectFederationSummaryOut{LastSuccessfulSyncAt: lastSuccess}
	if binding.Role == db.FederationRoleHub {
		summary.Role = api.ProjectFederationRoleRoot
		if b.owner {
			summary.RootAuthorityUID = b.instanceUID
		}
		summary.ConnectionState = api.ProjectFederationStateEnabled
		if !binding.Enabled {
			summary.ConnectionState = api.ProjectFederationStatePaused
		}
		return summary
	}

	summary.Role = api.ProjectFederationRoleLeaf
	upstream := &api.ProjectFederationUpstreamOut{Catalog: api.ProjectFederationCatalogOut{Status: api.ProjectFederationCatalogWithheld}}
	var credential *config.FederationCredentialRecord
	if b.owner {
		upstream.Catalog.Status = api.ProjectFederationCatalogUnknown
		if b.credentialErr == nil {
			record, found := b.credentials[project.UID]
			if found && matchesBinding(record, binding) {
				credential = &record
				upstream = recordedUpstream(record)
			} else {
				// A verified absence is different from a failed or withheld read.
				credential = &config.FederationCredentialRecord{}
			}
		}
	}
	// The per-project federation status route exposes this UID for active projects.
	if b.owner || project.DeletedAt == nil {
		upstream.ProjectUID = binding.HubProjectUID
	}
	summary.Upstream = upstream
	if relay := binding.RelayConfig; relay != nil {
		if relay.ServeDownstream {
			summary.Role = api.ProjectFederationRoleRelay
		}
		if b.owner {
			summary.RootAuthorityUID = relay.AuthorityUID
			upstream.InstanceUID = relay.UpstreamInstanceUID
		}
	}

	failing := syncFailing(lastSuccess, syncStatus.LastErrorAt)
	if binding.RelayConfig != nil {
		summary.ConnectionState = bridgeConnectionState(bridgeStateFacts{
			Credential:      credential,
			Succeeded:       !b.owner && lastSuccess != nil,
			Revoked:         binding.RelayConfig.UpstreamRevoked,
			Paused:          !binding.Enabled,
			Failing:         failing,
			SigningRejected: syncSigningRejected(failing, syncStatus.LastError),
		})
		return summary
	}
	if credential != nil && pendingNativeEnrollment(project, binding, *credential) {
		// A retained bridge enrollment is replacing this native binding: report
		// the pending setup, not the old native connection.
		summary.ConnectionState = api.ProjectFederationStateEnrollmentPending
		return summary
	}
	blocked := credential != nil && (credential.ProviderAuthorizationPending || credential.LeavePending)
	summary.ConnectionState = nativeConnectionState(binding, lastSuccess, failing || blocked)
	return summary
}

func pendingRelayEnrollment(project db.Project, credential config.FederationCredentialRecord) bool {
	return credential.EnrollmentPending && credential.SpokeProjectName == project.Name
}

func pendingNativeEnrollment(project db.Project, binding db.FederationBinding, credential config.FederationCredentialRecord) bool {
	return pendingRelayEnrollment(project, credential) && binding.Role == db.FederationRoleSpoke &&
		credential.Actor == binding.Actor && matchesBinding(credential, binding)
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

func matchesBinding(credential config.FederationCredentialRecord, binding db.FederationBinding) bool {
	return credential.HubProjectID == binding.HubProjectID &&
		strings.TrimRight(credential.HubURL, "/") == strings.TrimRight(binding.HubURL, "/")
}
