package api

import "time"

// ProjectFederationAPIVersion gates include=federation. Older daemons
// silently ignore unknown include tokens.
const ProjectFederationAPIVersion = "0.138.0"

// Federation roles reported by ProjectFederationSummaryOut.Role.
const (
	ProjectFederationRoleStandalone = "standalone"
	ProjectFederationRoleRoot       = "root"
	ProjectFederationRoleRelay      = "relay"
	ProjectFederationRoleLeaf       = "leaf"
)

// Connection states reported by ProjectFederationSummaryOut.ConnectionState.
// They are locally recorded state, not a reachability probe.
const (
	ProjectFederationStateUnconfigured      = "unconfigured"
	ProjectFederationStateEnabled           = "enabled"
	ProjectFederationStateConnected         = "connected"
	ProjectFederationStatePaused            = "paused"
	ProjectFederationStateEnrollmentPending = "enrollment_pending"
	ProjectFederationStateRevoked           = "revoked"
	ProjectFederationStateSigningRejected   = "signing_rejected"
	ProjectFederationStateOffline           = "offline"
	ProjectFederationStateUnknown           = "unknown"
)

// Catalog statuses reported by ProjectFederationCatalogOut.Status.
const (
	ProjectFederationCatalogKnown        = "known"
	ProjectFederationCatalogUnconfigured = "unconfigured"
	ProjectFederationCatalogUnknown      = "unknown"
	ProjectFederationCatalogWithheld     = "withheld"
)

// ProjectFederationSummaryOut is the compact federation context returned for
// each project by GET /api/v1/projects?include=federation. It is built only
// from state this daemon recorded locally: it never reaches an upstream, so it
// is not a live health check or a global inventory. ProjectOut.Name and UID
// remain the local identity.
type ProjectFederationSummaryOut struct {
	// Role is standalone, root, relay or leaf. Pausing or revoking a binding
	// does not change its role.
	Role string `json:"role" enum:"standalone,root,relay,leaf"`
	// ConnectionState is the locally recorded state of the binding.
	ConnectionState string `json:"connection_state" enum:"unconfigured,enabled,connected,paused,enrollment_pending,revoked,signing_rejected,offline,unknown"`
	// Upstream describes the immediate upstream of a spoke binding. It is
	// omitted for standalone and root projects.
	Upstream *ProjectFederationUpstreamOut `json:"upstream,omitempty"`
	// RootAuthorityUID is the instance UID of the root authority when this
	// daemon knows it. It is omitted when unknown, such as for a native
	// spoke binding recorded before relay negotiation.
	RootAuthorityUID string `json:"root_authority_uid,omitempty"`
	// LastSuccessfulSyncAt is the newest recorded successful sync, or null when
	// none is recorded.
	LastSuccessfulSyncAt *time.Time `json:"last_successful_sync_at"`
}

// ProjectFederationUpstreamOut identifies the immediate upstream of a project,
// which is not necessarily the root authority.
type ProjectFederationUpstreamOut struct {
	// Catalog is the upstream catalog name recorded in the local credential
	// metadata. It is distinct from the project's workspace aliases.
	Catalog ProjectFederationCatalogOut `json:"catalog"`
	// InstanceUID is the immediate upstream's instance UID, recorded for
	// negotiated relay bindings only.
	InstanceUID string `json:"instance_uid,omitempty"`
	// ProjectUID is the upstream project's UID.
	ProjectUID string `json:"project_uid,omitempty"`
	// ProjectName is the upstream project's name when this daemon recorded one
	// and the caller may see credential-derived names.
	ProjectName string `json:"project_name,omitempty"`
}

// ProjectFederationCatalogOut reports whether the upstream catalog name is
// known. Status is known, unconfigured, unknown or withheld.
type ProjectFederationCatalogOut struct {
	Status string `json:"status" enum:"known,unconfigured,unknown,withheld"`
	Name   string `json:"name,omitempty"`
}
