package daemon

import (
	"cmp"
	"context"
	"errors"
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
	Credential      *config.FederationCredentialMetadata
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
	case f.Credential != nil && f.Credential.Status == api.ProjectFederationStateEnrollmentPending:
		return api.ProjectFederationStateEnrollmentPending
	case f.Paused:
		return api.ProjectFederationStatePaused
	case f.SigningRejected:
		return api.ProjectFederationStateSigningRejected
	case f.Failing || (f.Credential != nil && (!f.Credential.TokenPresent || f.Credential.LeavePending)):
		return api.ProjectFederationStateOffline
	case f.Credential == nil && !f.Succeeded:
		return api.ProjectFederationStateUnknown
	default:
		return api.ProjectFederationStateConnected
	}
}

// workspaceFederationSummary reads only recorded local state. Restricted
// readers never receive daemon identities or credential-derived names.
func workspaceFederationSummary(ctx context.Context, cfg ServerConfig, selected api.ProjectOut) (*api.ProjectFederationSummaryOut, error) {
	project := db.Project{ID: selected.ID, Name: selected.Name, UID: selected.UID}
	binding, err := cfg.DB.FederationBindingByProject(ctx, project.ID)
	bound := err == nil
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return nil, err
	}
	builder := projectFederationBuilder{owner: projectDiagnosticOwnerAuthority(ctx) && !hostAccessGoverns(ctx), instanceUID: cfg.DB.InstanceUID()}
	if builder.owner && (!bound || binding.Role != db.FederationRoleHub) {
		store := cfg.federationCredentialStore()
		builder.credentials = make(map[string]config.FederationCredentialMetadata)
		if reader, ok := store.(config.FederationCredentialRecordReader); ok {
			builder.credentials, err = reader.FederationCredentialRecords(ctx)
			if err == nil && !bound {
				builder.reservation, err = workspaceReservation(builder.credentials, project)
			}
		} else {
			var credential config.FederationCredential
			var found bool
			credential, found, err = store.FederationCredential(ctx, project.UID)
			if err == nil && found {
				builder.credentials[project.UID] = credential.Metadata()
			}
			if err == nil && !bound {
				if managed, ok := store.(config.FederationManagedCredentialStore); ok {
					var reservation config.FederationManagedCredentialReservation
					reservation, found, err = config.FindProjectManagedCredential(ctx, managed, project.UID, project.Name)
					if err == nil && found {
						builder.reservation = reservation.ProjectUID
						builder.credentials[reservation.ProjectUID] = reservation.Credential.Metadata()
					}
				} else if !found {
					err = errors.ErrUnsupported
				}
			}
		}
		if err != nil {
			return nil, err
		}
	}
	if !bound {
		return new(builder.unbound(project)), nil
	}
	if binding.RelayConfig != nil {
		if err := binding.RelayConfig.Validate(builder.instanceUID); err != nil {
			return nil, err
		}
	}
	status, err := cfg.DB.FederationSyncStatusByProject(ctx, project.ID)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return nil, err
	}
	builder.syncStatus = status
	return new(builder.bound(project, binding)), nil
}

// workspaceReservation mirrors managed reservation selection using one redacted snapshot.
func workspaceReservation(records map[string]config.FederationCredentialMetadata, project db.Project) (string, error) {
	var identity, named string
	for uid, record := range records {
		if !record.ManagedByConfig {
			continue
		}
		if record.ProviderStatus != "" && (uid == project.UID || record.ProviderLocalProjectUID == project.UID) {
			if identity != "" {
				return "", config.ErrFederationCredentialConflict
			}
			identity = uid
		}
	}
	if identity != "" {
		return identity, nil
	}
	for uid, record := range records {
		if record.ManagedByConfig && strings.TrimSpace(record.SpokeProjectName) == project.Name {
			if named != "" {
				return "", config.ErrFederationCredentialConflict
			}
			named = uid
		}
	}
	if named != "" && records[named].ProviderStatus != "" {
		return "", nil
	}
	return named, nil
}

type projectFederationBuilder struct {
	owner       bool
	instanceUID string
	credentials map[string]config.FederationCredentialMetadata
	reservation string
	syncStatus  db.FederationSyncStatus
}

// unbound summarizes a project with no federation binding. Only a diagnostic
// owner can see a retained pending enrollment for it.
func (b projectFederationBuilder) unbound(project db.Project) api.ProjectFederationSummaryOut {
	summary := api.ProjectFederationSummaryOut{Role: api.ProjectFederationRoleStandalone, ConnectionState: api.ProjectFederationStateUnconfigured}
	key, reserved := b.reservation, b.reservation != ""
	credential := b.credentials[cmp.Or(key, project.UID)]
	switch {
	case credential.LeavePending:
		summary.ConnectionState = api.ProjectFederationStateOffline
	case credential.ProviderEnrollment || (reserved && credential.ProviderStatus == "") || pendingRelayEnrollment(project, credential):
		summary.ConnectionState = api.ProjectFederationStateEnrollmentPending
		summary.Upstream = recordedUpstream(credential)
		if !credential.ProviderEnrollment || (key != "" && key != project.UID) {
			summary.Upstream.ProjectUID = cmp.Or(key, project.UID)
		}
	}
	return summary
}

func recordedUpstream(credential config.FederationCredentialMetadata) *api.ProjectFederationUpstreamOut {
	catalog := api.ProjectFederationCatalogOut{Status: api.ProjectFederationCatalogUnconfigured}
	if credential.HubCatalog != "" {
		catalog.Status, catalog.Name = api.ProjectFederationCatalogKnown, credential.HubCatalog
	}
	return &api.ProjectFederationUpstreamOut{Catalog: catalog, ProjectName: credential.HubProjectName}
}

func (b projectFederationBuilder) bound(project db.Project, binding db.FederationBinding) api.ProjectFederationSummaryOut {
	syncStatus := b.syncStatus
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
	var credential *config.FederationCredentialMetadata
	if b.owner {
		upstream.Catalog.Status = api.ProjectFederationCatalogUnknown
		record, found := b.credentials[project.UID]
		if found && matchesBinding(record, binding) {
			credential = &record
			upstream = recordedUpstream(record)
		} else {
			// A verified absence is different from a withheld read.
			credential = &config.FederationCredentialMetadata{}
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

	blocked := credential != nil && (credential.LeavePending || (credential.ProviderStatus != "" && credential.ProviderStatus != "ready"))
	failing := syncFailing(lastSuccess, syncStatus.LastErrorAt)
	if binding.RelayConfig != nil {
		summary.ConnectionState = bridgeConnectionState(bridgeStateFacts{
			Credential:      credential,
			Succeeded:       lastSuccess != nil && !b.owner,
			Revoked:         binding.RelayConfig.UpstreamRevoked,
			Paused:          !binding.Enabled,
			Failing:         failing || blocked,
			SigningRejected: syncSigningRejected(failing, syncStatus.LastError),
		})
		return summary
	}
	if credential != nil && pendingNativeEnrollment(project, binding, *credential) {
		// A retained bridge enrollment supersedes the old native connection.
		summary.ConnectionState = api.ProjectFederationStateEnrollmentPending
		return summary
	}
	summary.ConnectionState = nativeConnectionState(binding, lastSuccess, failing || blocked)
	return summary
}

func pendingRelayEnrollment(project db.Project, credential config.FederationCredentialMetadata) bool {
	return credential.Status == api.ProjectFederationStateEnrollmentPending && credential.SpokeProjectName == project.Name
}

func pendingNativeEnrollment(project db.Project, binding db.FederationBinding, credential config.FederationCredentialMetadata) bool {
	return pendingRelayEnrollment(project, credential) && binding.Role == db.FederationRoleSpoke &&
		credential.Actor == binding.Actor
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

func matchesBinding(credential config.FederationCredentialMetadata, binding db.FederationBinding) bool {
	return credential.HubProjectID == binding.HubProjectID &&
		strings.TrimRight(credential.HubURL, "/") == strings.TrimRight(binding.HubURL, "/")
}
