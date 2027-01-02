package api //nolint:revive // package name "api" is fixed by Plan 1 §4 wire-types layout.

import (
	"encoding/json/jsontext"
	"fmt"
	"time"

	"go.kenn.io/kata/internal/db"
)

// FederationSearchRequest searches a shared project on its hub.
type FederationSearchRequest struct {
	ProjectID     int64    `path:"project_id"`
	Authorization string   `header:"Authorization"`
	Query         string   `query:"q" required:"true"`
	Auto          bool     `query:"auto,omitempty" doc:"Fall back to keyword search when the hub cannot run semantic search. Absent means strict semantic."`
	Limit         int      `query:"limit,omitempty"`
	Status        string   `query:"status,omitempty" enum:"open,closed"`
	Labels        []string `query:"label,explode"`
	ExcludeLabels []string `query:"exclude_label,explode"`
}

// FederationSearchHit contains a ranked issue from a hub search.
type FederationSearchHit struct {
	Issue     db.Issue `json:"issue"`
	Score     float64  `json:"score"`
	WebURL    string   `json:"web_url,omitempty"`
	MatchedIn []string `json:"matched_in,omitempty"`
}

// FederationSearchResponseBody contains the hub's search results and mode.
type FederationSearchResponseBody struct {
	Hits           []FederationSearchHit `json:"hits"`
	Bounded        bool                  `json:"bounded"`
	Mode           string                `json:"mode,omitempty"`
	DegradedReason string                `json:"degraded_reason,omitempty"`
}

// FederationSearchResponse contains the hub's ranked issues and search bound.
type FederationSearchResponse struct {
	Body FederationSearchResponseBody
}

// EnableProjectFederationRequest enables pull federation on one hub project.
type EnableProjectFederationRequest struct {
	ProjectID int64 `path:"project_id"`
	Body      struct {
		Actor string `json:"actor,omitempty"`
	}
}

// ProjectFederationRequest reads federation metadata for one project.
type ProjectFederationRequest struct {
	ProjectID            int64 `path:"project_id"`
	RelayProtocolVersion int   `query:"relay_protocol_version" minimum:"1" maximum:"1" doc:"Check existing cross-project links before relay enrollment. Links within a shared group are allowed; other links return 409 relay_cross_project_links."`
}

// RewriteAuthorIdentityRequest rewrites one exact author identity across a
// non-federated project's current rows.
type RewriteAuthorIdentityRequest struct {
	ProjectID int64 `path:"project_id"`
	Body      struct {
		Actor string `json:"actor,omitempty"`
		From  string `json:"from"`
		To    string `json:"to"`
	}
}

// FederationStatusRequest reads status for all locally bound federation
// projects through the normal local/admin daemon auth surface.
// include=archived also surfaces bindings whose project is archived, so a
// leave on an archived bound spoke can run the full bound path instead of
// misclassifying it as standalone.
type FederationStatusRequest struct {
	Include string `query:"include"`
}

// ProjectFederationStatusRequest reads status for one locally bound
// federation project through the normal local/admin daemon auth surface.
type ProjectFederationStatusRequest struct {
	ProjectID  int64 `path:"project_id"`
	Compact    bool  `query:"compact,omitempty" doc:"Omit relay checkpoint capacity measurement. Error details are unchanged unless omit_errors is also set."`
	OmitErrors bool  `query:"omit_errors,omitempty" doc:"Remove error text from the status: the sync error, held-back batch errors, the embedding producer error, and the relay checkpoint error. State, timestamps, and counts remain, and has_sync_error reports whether a sync error was removed."`
}

// SkipFederationQuarantineRequest skips one quarantined federation batch
// through the local/admin daemon auth surface.
type SkipFederationQuarantineRequest struct {
	ProjectID    int64  `path:"project_id"`
	QuarantineID int64  `path:"quarantine_id"`
	Confirm      string `header:"X-Kata-Confirm"`
	Body         struct {
		Actor  string `json:"actor"`
		Reason string `json:"reason,omitempty"`
	}
}

// RetryFederationQuarantineRequest releases one quarantined push batch for
// retry through the local/admin daemon auth surface. Unlike skip, retry leaves
// the push cursor unchanged so the same events are sent again.
type RetryFederationQuarantineRequest struct {
	ProjectID    int64  `path:"project_id"`
	QuarantineID int64  `path:"quarantine_id"`
	Confirm      string `header:"X-Kata-Confirm"`
	Body         struct {
		Actor  string `json:"actor"`
		Reason string `json:"reason,omitempty"`
	}
}

// FederationProjectMetadataRequest reads federation metadata through the
// enrollment-authenticated transport surface.
type FederationProjectMetadataRequest struct {
	EventFeatures string `header:"X-Kata-Event-Features"`
	ProjectID     int64  `path:"project_id"`
	Authorization string `header:"Authorization"`
}

// ProjectFederationBody is the hub metadata a trusted spoke needs before it
// begins project-scoped event polling.
type ProjectFederationBody struct {
	ClaimNextReady         bool            `json:"claim_next_ready,omitempty" doc:"Supports claiming the next ready issue from a spoke."`
	NativeCronWrites       bool            `json:"native_cron_writes,omitempty" doc:"Supports native recurring job writes using direct project-scoped push enrollments."`
	Relay                  *RelayHandshake `json:"relay,omitempty"`
	ProjectID              int64           `json:"project_id"`
	ProjectUID             string          `json:"project_uid"`
	ProjectName            string          `json:"project_name"`
	ReplayHorizonEventID   int64           `json:"replay_horizon_event_id"`
	BaselineThroughEventID int64           `json:"baseline_through_event_id"`
	RelayLinksChecked      bool            `json:"relay_links_checked,omitempty" doc:"True when relay_protocol_version was requested and all existing cross-project links are allowed within the shared group. Older daemons omit it."`
}

// ProjectFederationResponse wraps ProjectFederationBody.
type ProjectFederationResponse struct {
	EventFeatures         string `header:"X-Kata-Event-Features"`
	RequiredEventFeatures string `header:"X-Kata-Required-Event-Features"`
	Body                  ProjectFederationBody
}

// RewriteAuthorIdentityResponse returns per-field rewrite counts.
type RewriteAuthorIdentityResponse struct {
	Body db.RewriteAuthorIdentityResult
}

// FederationStatusResponse wraps FederationStatusBody.
type FederationStatusResponse struct {
	Body FederationStatusBody
}

// FederationStatusBody is the stable operator-facing federation status
// envelope. A non-federated database returns an empty statuses array.
type FederationStatusBody struct {
	Statuses []FederationProjectStatus `json:"statuses"`
}

// FederationProjectStatus summarizes one local project's federation health.
type FederationProjectStatus struct {
	Embedding                   *FederationEmbeddingStatus            `json:"embedding,omitempty"`
	ProjectID                   int64                                 `json:"project_id"`
	ProjectUID                  string                                `json:"project_uid"`
	ProjectName                 string                                `json:"project_name"`
	Role                        string                                `json:"role"`
	Enabled                     bool                                  `json:"enabled"`
	PushEnabled                 bool                                  `json:"push_enabled"`
	BoundActor                  string                                `json:"bound_actor,omitempty"`
	HubURL                      string                                `json:"hub_url,omitempty"`
	HubCatalog                  string                                `json:"hub_catalog,omitempty" doc:"Name of the hub in this daemon's catalog, recorded when the project joined or was last rebound to a new hub address. Returned only to daemon owners, and only while the stored credential matches the bound hub and hub project."`
	HubProjectID                int64                                 `json:"hub_project_id,omitempty,omitzero"`
	HubProjectUID               string                                `json:"hub_project_uid,omitempty"`
	Capabilities                string                                `json:"capabilities,omitempty"`
	AllowInsecure               bool                                  `json:"allow_insecure,omitempty,omitzero"`
	CredentialStatus            string                                `json:"credential_status,omitempty"`
	ProviderStatus              string                                `json:"provider_status,omitempty"`
	CredentialExpiresAt         *time.Time                            `json:"credential_expires_at,omitempty"`
	PullCursorEventID           int64                                 `json:"pull_cursor_event_id"`
	PushCursorEventID           int64                                 `json:"push_cursor_event_id"`
	PendingPushCount            int64                                 `json:"pending_push_count"`
	PendingPushHighWaterEventID int64                                 `json:"pending_push_high_water_event_id"`
	EnrollmentCount             int64                                 `json:"enrollment_count"`
	LiveClaimCount              int64                                 `json:"live_claim_count"`
	PendingClaimCount           int64                                 `json:"pending_claim_count"`
	ActiveQuarantineCount       int64                                 `json:"active_quarantine_count"`
	ActiveQuarantines           []FederationQuarantineSummary         `json:"active_quarantines"`
	ResetBlocker                string                                `json:"reset_blocker,omitempty"`
	RootSigningKey              string                                `json:"root_signing_key,omitempty" enum:"available,unavailable"`
	RelayCheckpointBytes        int64                                 `json:"relay_checkpoint_bytes,omitempty,omitzero" doc:"Measured size in bytes of the signed relay reset checkpoint this root would build for the project now. Present only for hub projects rooted on this daemon."`
	RelayCheckpointCapacity     int64                                 `json:"relay_checkpoint_capacity_bytes,omitempty,omitzero" doc:"Largest relay reset checkpoint this root builds. New relay enrollments are refused with 409 relay_project_too_large once relay_checkpoint_bytes exceeds it. Present only for hub projects rooted on this daemon."`
	RelayCheckpointError        string                                `json:"relay_checkpoint_error,omitempty" doc:"Why the relay checkpoint could not be measured for this status read. The size fields are omitted while it is set."`
	UnresolvedViolationCount    int64                                 `json:"unresolved_violation_count"`
	RecentViolationCount        int64                                 `json:"recent_violation_count"`
	RecentViolations            []FederationViolationSummary          `json:"recent_violations"`
	HistoryStartsAt             *time.Time                            `json:"history_starts_at,omitempty" doc:"When this spoke's copy of the project's history starts. The hub may have older history. Omitted for hubs, relay spokes, and spokes that have not pulled the project yet."`
	LastSyncAt                  *time.Time                            `json:"last_sync_at,omitempty"`
	LastSuccessfulSyncAt        *time.Time                            `json:"last_successful_sync_at,omitempty"`
	LastPullStartedAt           *time.Time                            `json:"last_pull_started_at,omitempty"`
	LastPullSuccessAt           *time.Time                            `json:"last_pull_success_at,omitempty"`
	LastPushStartedAt           *time.Time                            `json:"last_push_started_at,omitempty"`
	LastPushSuccessAt           *time.Time                            `json:"last_push_success_at,omitempty"`
	LastErrorAt                 *time.Time                            `json:"last_error_at,omitempty"`
	LastError                   *string                               `json:"last_error,omitempty"`
	LastHubErrors               []ErrorBody                           `json:"last_hub_errors,omitempty" doc:"Hub error responses in the last sync error, in order, with the code, message, hint, and data each hub sent. Absent when that error holds no hub error response or when omit_errors removed the error text."`
	HasSyncError                bool                                  `json:"has_sync_error,omitempty" doc:"True when a sync error was recorded and omit_errors removed its text."`
	LastResetAt                 *time.Time                            `json:"last_reset_at,omitempty"`
	SyncRetry                   *FederationSyncRetry                  `json:"sync_retry,omitempty" doc:"Present while the federation runner for this database waits to retry this spoke binding, or while a hub-wide pause after a 429 or 503 holds its downloads. Uploads may continue during a hub-wide pause when the project has no failures of its own."`
	Reconciliation              *FederationConfigReconciliationStatus `json:"reconciliation,omitempty" doc:"Present while this daemon's declarative federation reconciler has not yet converged this project's mapping."`
}

// FederationConfigReconciliationStatus reports one configured mapping's
// sanitized convergence state while it is pending or conflicted.
type FederationConfigReconciliationStatus struct {
	State             string     `json:"state" enum:"pending,conflict" doc:"pending: awaiting an attempt or retrying a runtime failure. conflict: incompatible configuration, credentials, local binding, or terminal provider decision."`
	LastAttemptAt     *time.Time `json:"last_attempt_at,omitempty"`
	NextAttemptAt     *time.Time `json:"next_attempt_at,omitempty"`
	LastErrorCategory string     `json:"last_error_category,omitempty"`
	LastErrorStatus   int        `json:"last_error_status,omitempty,omitzero"`
}

// FederationSyncRetry is a spoke binding's automatic retry schedule after the
// hub refused, throttled, or could not serve its last attempt, or while a
// hub-wide pause holds its downloads.
type FederationSyncRetry struct {
	Reason        string    `json:"reason" enum:"refused,unavailable,relay_cross_project_links" doc:"refused: the hub rejected the credential (401 or 403); it waits up to 15 minutes between attempts, or longer when the hub also sent Retry-After, and retries at once when the credential or binding changes. unavailable: the hub gave no answer or returned 429, 500, 502, 503, or 504; it waits one sync interval after a refused or reset connection or a 502. After anything else, including a timeout or a 504, the wait grows up to 5 minutes. Either wait is longer when the sync interval or the hub's Retry-After is longer. relay_cross_project_links: a relay hub refused the project's cross-project issue links."`
	HTTPStatus    int       `json:"http_status" doc:"Hub response status of the last attempt, or 0 when no answer arrived. When failures is 0, the status of the refusal that set the current hub-wide pause deadline."`
	Failures      int       `json:"failures" doc:"Consecutive attempts by this binding that ended for this reason. 0 when only a hub-wide pause holds it."`
	NextAttemptAt time.Time `json:"next_attempt_at" doc:"When the current wait ends. The next attempt is on the runner's first pass at or after this time, except that after a refused or reset connection, or a 502 without Retry-After, the next scheduled pass tries even if it comes earlier. When failures is 0, a hub-wide pause holds only downloads, and uploads may continue before it."`
}

// FederationQuarantineSummary is an unresolved poisoned federation batch shown
// to operators.
type FederationQuarantineSummary struct {
	ID           int64     `json:"id"`
	Direction    string    `json:"direction"`
	FirstEventID int64     `json:"first_event_id"`
	LastEventID  int64     `json:"last_event_id"`
	EventUIDs    []string  `json:"event_uids"`
	Error        string    `json:"error"`
	CreatedAt    time.Time `json:"created_at"`
}

// SkipFederationQuarantineResponse returns the skipped quarantine.
type SkipFederationQuarantineResponse struct {
	Body FederationQuarantineSummary
}

// RetryFederationQuarantineResponse returns the quarantine released for retry.
type RetryFederationQuarantineResponse struct {
	Body FederationQuarantineSummary
}

// FederationViolationSummary is an unresolved claim violation shown in
// operator federation status.
type FederationViolationSummary struct {
	EventID                    int64     `json:"event_id"`
	EventUID                   string    `json:"event_uid"`
	IssueUID                   string    `json:"issue_uid"`
	ShortID                    string    `json:"short_id,omitempty"`
	OffendingEventUID          string    `json:"offending_event_uid,omitempty"`
	OffendingEventType         string    `json:"offending_event_type,omitempty"`
	OffendingOriginInstanceUID string    `json:"offending_origin_instance_uid,omitempty"`
	Reason                     string    `json:"reason,omitempty"`
	Actor                      string    `json:"actor,omitempty"`
	At                         time.Time `json:"at"`
}

// CreateFederationEnrollmentRequest creates a hidden hub-side transport
// credential for one spoke.
type CreateFederationEnrollmentRequest struct {
	Body struct {
		SpokeName                    string                  `json:"spoke_name,omitempty"`
		HubURL                       string                  `json:"hub_url,omitempty"`
		AllowInsecure                bool                    `json:"allow_insecure,omitempty,omitzero"`
		SpokeInstanceUID             string                  `json:"spoke_instance_uid"`
		ProjectID                    *int64                  `json:"project_id"`
		Capabilities                 string                  `json:"capabilities"`
		Token                        string                  `json:"token,omitempty"`
		Actor                        string                  `json:"actor,omitempty"`
		AllowAdoptionSnapshotAuthors bool                    `json:"allow_adoption_snapshot_authors,omitempty,omitzero"`
		Relay                        *RelayEnrollmentOptions `json:"relay,omitempty"`
	}
}

// RelayEnrollmentOptions opts into credential-bound, project-only relay mode.
type RelayEnrollmentOptions struct {
	ProtocolVersion int  `json:"protocol_version"`
	ServeDownstream bool `json:"serve_downstream,omitempty"`
	RebindParent    bool `json:"rebind_parent,omitempty" doc:"Explicitly rebind the retained relay token to this live same-account API credential, preserving its binding and cursors."`
}

// RelayHandshake pins the root and hop identity through the already trusted
// enrollment connection. It carries no source-label authority or private keys.
type RelayHandshake struct {
	EmbeddingProducer   *db.ProjectEmbeddingProducer `json:"embedding_producer,omitempty"`
	ProtocolVersion     int                          `json:"protocol_version"`
	BindingUID          string                       `json:"binding_uid"`
	UpstreamInstanceUID string                       `json:"upstream_instance_uid"`
	ResetEpoch          int64                        `json:"reset_epoch"`
	ResetRequired       bool                         `json:"reset_required"`
	HubPath             []string                     `json:"hub_path"`
	Root                db.RootKeyPin                `json:"root"`
	EnrollmentRoot      *db.RootKeyPin               `json:"enrollment_root,omitempty"`
	RootKeyTransitions  []db.RootKeyTransition       `json:"root_key_transitions,omitempty"`
	// PendingArtifactOffers tells a relay that this hub still holds artifact
	// offers for its enrollment, so its local embedding producer waits for
	// the federation runner instead of generating duplicates.
	PendingArtifactOffers bool `json:"pending_artifact_offers,omitempty,omitzero" doc:"Whether this hub holds artifact offers the presenting enrollment has not accepted yet. Set only on metadata reads by an enrolled relay."`
	// HasCursors reports whether the hub populated the stream cursor and digest
	// fields below for this enrollment's active epoch so peers can detect backup
	// rollbacks on either side before exchanging new edits.
	HasCursors                  bool   `json:"has_cursors,omitempty,omitzero"`
	EventAcknowledgedThrough    int64  `json:"event_acknowledged_through,omitempty,omitzero"`
	EventHead                   int64  `json:"event_head,omitempty,omitzero"`
	EventHeadDigest             string `json:"event_head_digest,omitempty,omitzero"`
	ReceiptAcknowledgedThrough  int64  `json:"receipt_acknowledged_through,omitempty,omitzero"`
	ReceiptHead                 int64  `json:"receipt_head,omitempty,omitzero"`
	ReceiptHeadDigest           string `json:"receipt_head_digest,omitempty,omitzero"`
	AcceptedEventThrough        int64  `json:"accepted_event_through,omitempty,omitzero"`
	AcceptedEventDigest         string `json:"accepted_event_digest,omitempty,omitzero"`
	ArtifactAcknowledgedThrough int64  `json:"artifact_acknowledged_through,omitempty,omitzero"`
	ArtifactHead                int64  `json:"artifact_head,omitempty,omitzero"`
	ArtifactHeadDigest          string `json:"artifact_head_digest,omitempty,omitzero"`
	AcceptedArtifactThrough     int64  `json:"accepted_artifact_through,omitempty,omitzero"`
	AcceptedArtifactDigest      string `json:"accepted_artifact_digest,omitempty,omitzero"`
	OfferedArtifactThrough      int64  `json:"offered_artifact_through,omitempty,omitzero"`
	OfferedArtifactDigest       string `json:"offered_artifact_digest,omitempty,omitzero"`
	RootRollback                bool   `json:"root_rollback,omitempty,omitzero"`
}

// RelayOfferRequest selects an authenticated stream prefix or exact offered artifact misses.
type RelayOfferRequest struct {
	EventFeatures   string   `header:"X-Kata-Event-Features"`
	ProjectID       int64    `path:"project_id"`
	Authorization   string   `header:"Authorization"`
	Stream          string   `query:"stream" enum:"events,receipts,artifacts"`
	Limit           int      `query:"limit" default:"100" minimum:"1" maximum:"1024"`
	ArtifactDigests []string `query:"artifact_digest,explode" maxItems:"32"`
	Epoch           int64    `query:"epoch" minimum:"0"`
}

// RelayResetRequest requests a checkpoint for the presented project transport grant.
type RelayResetRequest struct {
	EventFeatures string `header:"X-Kata-Event-Features"`
	ProjectID     int64  `path:"project_id"`
	Authorization string `header:"Authorization"`
	Epoch         int64  `query:"epoch" minimum:"0"`
	MinRootEpoch  int64  `query:"min_root_epoch" minimum:"0"`
}

// RelayResetResponse returns the retained signed checkpoint and its hop translation.
type RelayResetResponse struct {
	EventFeatures         string `header:"X-Kata-Event-Features"`
	RequiredEventFeatures string `header:"X-Kata-Required-Event-Features"`
	Body                  db.RelayResetCheckpoint
}

// RelayRootKeyTransitionsRequest offers retained signed rotations to a restored root.
type RelayRootKeyTransitionsRequest struct {
	ProjectID     int64  `path:"project_id"`
	Authorization string `header:"Authorization"`
	Body          struct {
		Transitions []RelayRootKeyTransition `json:"transitions"`
	}
}

// RelayRootKeyPin identifies a root authority's public key.
type RelayRootKeyPin struct {
	ProjectUID   string `json:"project_uid"`
	AuthorityUID string `json:"authority_uid"`
	KeyID        string `json:"key_id"`
	PublicKey    []byte `json:"public_key"`
	Retired      bool   `json:"retired,omitzero"`
}

// RelayRootKeyTransition carries a signed change to a root authority's key.
type RelayRootKeyTransition struct {
	Version       int             `json:"version"`
	PreviousKeyID string          `json:"previous_key_id"`
	Next          RelayRootKeyPin `json:"next"`
	Signature     []byte          `json:"signature,omitzero"`
}

// RelayRootKeyTransitionsResponse confirms that transitions were accepted.
type RelayRootKeyTransitionsResponse struct{}

// RelayOfferResponse returns the emitted prefix retained for retry.
type RelayOfferResponse struct {
	EventFeatures         string `header:"X-Kata-Event-Features"`
	RequiredEventFeatures string `header:"X-Kata-Required-Event-Features"`
	Body                  db.RelayBatch
}

// RelayAcceptRequest submits an authenticated batch for durable prefix acceptance.
type RelayAcceptRequest struct {
	ProjectID     int64  `path:"project_id"`
	Authorization string `header:"Authorization"`
	Body          db.RelayBatch
}

// RelayAcceptResponse reports the exact durably accepted prefix.
type RelayAcceptResponse struct{ Body db.RelayAcceptance }

// RelayAckRequest acknowledges an emitted prefix in one stream and reset epoch.
type RelayAckRequest struct {
	ProjectID     int64  `path:"project_id"`
	Authorization string `header:"Authorization"`
	Body          struct {
		Stream  string `json:"stream" enum:"events,receipts,artifacts"`
		Epoch   int64  `json:"epoch" minimum:"1"`
		Through int64  `json:"through" minimum:"1"`
		Digest  string `json:"digest"`
	}
}

// RelayAckResponse reports whether the prefix acknowledgement committed.
type RelayAckResponse struct {
	Body struct {
		Acknowledged bool `json:"acknowledged"`
	}
}

// FederationEnrollmentOut is the API-owned enrollment representation. It
// deliberately omits token_hash; Token is populated only on creation.
type FederationEnrollmentOut struct {
	SpokeName        string                      `json:"spoke_name,omitempty"`
	ID               int64                       `json:"id"`
	SpokeInstanceUID string                      `json:"spoke_instance_uid"`
	ProjectID        *int64                      `json:"project_id"`
	Capabilities     string                      `json:"capabilities"`
	Actor            string                      `json:"actor"`
	CreatedAt        time.Time                   `json:"created_at"`
	UpdatedAt        time.Time                   `json:"updated_at"`
	RevokedAt        *time.Time                  `json:"revoked_at,omitempty"`
	Token            string                      `json:"token,omitempty"`
	Join             *FederationJoinInstructions `json:"join,omitempty"`
	Relay            *RelayHandshake             `json:"relay,omitempty"`
}

// FederationJoinInstructions describes the exact project and transport authority
// for a spoke join. JoinCommand is empty when the grant cannot support a join
// or no hub URL was supplied or configured.
type FederationJoinInstructions struct {
	HubURL                 string `json:"hub_url"`
	HubProjectID           int64  `json:"hub_project_id"`
	HubProjectUID          string `json:"hub_project_uid"`
	ProjectName            string `json:"project_name"`
	BaselineThroughEventID int64  `json:"baseline_through_event_id"`
	ReplayHorizonEventID   int64  `json:"replay_horizon_event_id"`
	Token                  string `json:"token"`
	Actor                  string `json:"actor"`
	Capabilities           string `json:"capabilities"`
	PushEnabled            bool   `json:"push_enabled"`
	AdoptExisting          bool   `json:"adopt_existing"`
	AllowInsecure          bool   `json:"allow_insecure"`
	JoinCommand            string `json:"join_command"`
}

// CreateFederationEnrollmentResponse wraps FederationEnrollmentOut.
type CreateFederationEnrollmentResponse struct {
	Body FederationEnrollmentOut
}

// RotateFederationEnrollmentRequest replaces project-scoped transport grants
// for one spoke with a caller-supplied credential.
type RotateFederationEnrollmentRequest struct {
	Body struct {
		SpokeInstanceUID             string `json:"spoke_instance_uid"`
		ProjectID                    int64  `json:"project_id" minimum:"1"`
		Capabilities                 string `json:"capabilities"`
		Token                        string `json:"token"`
		Actor                        string `json:"actor,omitempty"`
		AllowAdoptionSnapshotAuthors bool   `json:"allow_adoption_snapshot_authors,omitempty,omitzero"`
	}
}

// RotateFederationEnrollmentResponse wraps the active replacement grant.
type RotateFederationEnrollmentResponse struct {
	Body FederationEnrollmentOut
}

// ListFederationEnrollmentsRequest lists hub-side federation transport grants.
type ListFederationEnrollmentsRequest struct{}

// ListFederationEnrollmentsBody is returned by the hub-side enrollment audit
// endpoint. Tokens are never included.
type ListFederationEnrollmentsBody struct {
	Enrollments []FederationEnrollmentOut `json:"enrollments"`
}

// ListFederationEnrollmentsResponse wraps ListFederationEnrollmentsBody.
type ListFederationEnrollmentsResponse struct {
	Body ListFederationEnrollmentsBody
}

// RevokeFederationEnrollmentRequest revokes a hub-side federation transport
// grant by enrollment ID.
type RevokeFederationEnrollmentRequest struct {
	EnrollmentID int64 `path:"enrollment_id"`
}

// RevokeFederationEnrollmentBody confirms revocation. Revocation is
// idempotent at the DB level; an existing revoked row still reports revoked.
type RevokeFederationEnrollmentBody struct {
	ID      int64 `json:"id"`
	Revoked bool  `json:"revoked"`
}

// RevokeFederationEnrollmentResponse wraps RevokeFederationEnrollmentBody.
type RevokeFederationEnrollmentResponse struct {
	Body RevokeFederationEnrollmentBody
}

// CreateFederationReplicaRequest creates a local spoke project bound to a hub.
type CreateFederationReplicaRequest struct {
	Body struct {
		HubURL                 string  `json:"hub_url"`
		Certificate            *string `json:"certificate,omitempty" doc:"PEM certificates to trust instead of system roots for this HTTPS hub."`
		HubProjectID           int64   `json:"hub_project_id"`
		HubProjectUID          string  `json:"hub_project_uid"`
		ProjectName            string  `json:"project_name"`
		ReplayHorizonEventID   int64   `json:"replay_horizon_event_id"`
		BaselineThroughEventID int64   `json:"baseline_through_event_id,omitempty,omitzero"`
		SigningKeyID           string  `json:"signing_key_id,omitempty"`
		SigningKeyFile         string  `json:"signing_key_file,omitempty"`
		SigningKeyEnv          string  `json:"signing_key_env,omitempty"`
		Token                  string  `json:"token,omitempty"`
		Capabilities           string  `json:"capabilities,omitempty"`
		Actor                  string  `json:"actor,omitempty"`
		AllowInsecure          bool    `json:"allow_insecure,omitempty,omitzero"`
		PushEnabled            bool    `json:"push_enabled,omitempty,omitzero"`
		AdoptExisting          bool    `json:"adopt_existing,omitempty,omitzero"`
	}
}

// CreateFederationReplicaResponseBody is returned after binding a local spoke project.
type CreateFederationReplicaResponseBody struct {
	Project               ProjectOut                `json:"project"`
	Binding               FederationBindingOut      `json:"binding"`
	Adopted               bool                      `json:"adopted,omitempty,omitzero"`
	AdoptionSnapshotCount int64                     `json:"adoption_snapshot_count,omitempty,omitzero"`
	MovedIssues           []FederationMovedIssueOut `json:"moved_issues,omitempty" doc:"Issues that moved to another local project while this project was disconnected. They stay there and do not sync with the hub."`
}

// CreateFederationReplicaResponse wraps CreateFederationReplicaResponseBody.
type CreateFederationReplicaResponse struct {
	Body CreateFederationReplicaResponseBody
}

// RebindFederationReplicaRequest selects a daemon-owned catalog entry as the
// replacement endpoint for an existing spoke binding.
type RebindFederationReplicaRequest struct {
	ProjectID int64 `path:"project_id"`
	Body      RebindFederationReplicaRequestBody
}

// RebindFederationReplicaRequestBody selects only a daemon-owned catalog entry.
// The daemon captures and compares the ordinary binding and credential state
// internally before updating the endpoint.
// The daemon resolves the target URL itself so callers cannot redirect an
// enrollment credential to an arbitrary origin.
type RebindFederationReplicaRequestBody struct {
	HubCatalog string `json:"hub_catalog"`
}

// RebindFederationReplicaResponseBody reports the converged endpoint without
// exposing a configured path prefix or any credential material.
type RebindFederationReplicaResponseBody struct {
	Project   FederationRebindProjectOut `json:"project"`
	OldOrigin string                     `json:"old_origin"`
	NewOrigin string                     `json:"new_origin"`
	State     string                     `json:"state"`
}

// FederationRebindProjectOut is the narrow project identity returned by a
// rebind. Mutable metadata and lifecycle bookkeeping are intentionally absent.
type FederationRebindProjectOut struct {
	ID   int64  `json:"id"`
	UID  string `json:"uid"`
	Name string `json:"name"`
}

// RebindFederationReplicaResponse wraps RebindFederationReplicaResponseBody.
type RebindFederationReplicaResponse struct {
	Body RebindFederationReplicaResponseBody
}

// FederationPollEventsRequest is the enrollment-authenticated federation
// transport poll route. It mirrors PollEventsRequest but carries its own bearer
// header because the route bypasses daemon admin bearer auth.
type FederationPollEventsRequest struct {
	EventFeatures string      `header:"X-Kata-Event-Features"`
	ProjectID     int64       `path:"project_id"`
	Authorization string      `header:"Authorization"`
	AfterID       int64       `query:"after_id,omitempty"`
	IssueUID      string      `query:"issue_uid,omitempty" doc:"Read retained history only for an issue currently owned by this project, independently of the project cursor."`
	Limit         OptionalInt `query:"limit,omitempty"`
	Wait          OptionalInt `query:"wait,omitempty" doc:"Seconds the hub may hold a caught-up project poll until an event commits. The hub caps it at the value in X-Kata-Federation-Poll-Wait-Max and answers at once when it cannot hold the request."`
}

// FederationPollEventsResponse is a project event page. It advertises how long
// the hub may hold a caught-up poll.
type FederationPollEventsResponse struct {
	IssueUID              string `header:"X-Kata-Events-Issue-UID" doc:"Resolved subject UID when the issue filter is applied, including empty pages."`
	EventFeatures         string `header:"X-Kata-Event-Features"`
	RequiredEventFeatures string `header:"X-Kata-Required-Event-Features"`
	PollWaitMax           int    `header:"X-Kata-Federation-Poll-Wait-Max" doc:"Longest wait, in seconds, this hub accepts on a project event poll."`
	WatchMax              int    `header:"X-Kata-Federation-Watch-Max" doc:"Most projects, counting the route project, one federation event watch may name. Absent or 0 when this hub does not accept watches."`
	Body                  PollEventsBody
}

// FederationWatchEventsRequest waits on several projects at one hub, so a
// spoke bound to many projects holds one request instead of one per project.
// The route bearer authorizes the route project; every other project carries
// the token of its own enrollment.
type FederationWatchEventsRequest struct {
	EventFeatures string      `header:"X-Kata-Event-Features"`
	ProjectID     int64       `path:"project_id"`
	Authorization string      `header:"Authorization"`
	Wait          OptionalInt `query:"wait,omitempty" doc:"Seconds the hub may hold the watch while no named project has events after its cursor. The hub caps it at X-Kata-Federation-Poll-Wait-Max and answers at once when it cannot hold the request."`
	Body          FederationWatchEventsRequestBody
}

// FederationWatchEventsRequestBody names the route project's cursor and the
// other projects to watch.
type FederationWatchEventsRequestBody struct {
	AfterID  int64                    `json:"after_id" doc:"Cursor for the route project."`
	Projects []FederationWatchProject `json:"projects,omitempty" doc:"Other projects to watch, each with its own cursor and enrollment token."`
}

// FederationWatchProject is one project a watch names besides the route
// project.
type FederationWatchProject struct {
	ProjectID int64  `json:"project_id"`
	AfterID   int64  `json:"after_id"`
	Token     string `json:"token" doc:"Federation enrollment token that authorizes pulls from this project. Transport-only; the hub checks it like a route bearer and never stores it."`
}

// FederationWatchEventsResponse says which watched projects have events after
// their cursors. It carries no events; the spoke pulls those projects.
type FederationWatchEventsResponse struct {
	PollWaitMax int `header:"X-Kata-Federation-Poll-Wait-Max" doc:"Longest wait, in seconds, this hub accepts on a project event poll or watch."`
	WatchMax    int `header:"X-Kata-Federation-Watch-Max" doc:"Most projects, counting the route project, one watch may name."`
	Body        FederationWatchEventsBody
}

// FederationWatchEventsBody lists watched projects by hub project ID.
type FederationWatchEventsBody struct {
	Ready     []int64 `json:"ready" doc:"Projects the spoke should poll now: they have events or a reset after their cursor, or their own poll will report why it cannot read them."`
	Unwatched []int64 `json:"unwatched" doc:"Projects the hub did not watch because their token does not authorize pulls from them now, or because this request cannot carry supplemental tokens. Poll them individually."`
}

// FederationIngestEventsRequest is the enrollment-authenticated push transport
// route.
type FederationIngestEventsRequest struct {
	EventFeatures      string `header:"X-Kata-Event-Features"`
	ProjectID          int64  `path:"project_id"`
	Authorization      string `header:"Authorization"`
	PartialNotEnrolled bool   `query:"partial_not_enrolled,omitempty" doc:"When true on a non-adoption push batch, accept authorized events and return refused_events for events touching issues in unenrolled projects instead of rejecting the entire batch with 403."`
	Body               FederationIngestEventsRequestBody
}

// FederationIngestEventsRequestBody carries an all-or-nothing push batch.
type FederationIngestEventsRequestBody struct {
	// MoveSourceTokens proves authority outside the route enrollment's scope:
	// move sources and current owners of historical-envelope subjects or peers.
	// These credentials are transport-only, never events.
	MoveSourceTokens           map[string]string               `json:"move_source_tokens,omitempty" doc:"Supplemental project credentials proving move-source or current-project authority for fresh delayed events; transport-only, never persisted in event history."`
	SchemaVersion              int                             `json:"schema_version"`
	AdoptionBaseline           string                          `json:"adoption_baseline,omitempty"`
	AdoptionBaselineEndEventID int64                           `json:"adoption_baseline_end_event_id,omitempty,omitzero"`
	Events                     []FederationIngestEventEnvelope `json:"events,omitempty"`
}

// Federation adoption baseline markers describe whether a push ingest request
// carries a non-terminal or terminal chunk of an adoption snapshot baseline.
const (
	// FederationAdoptionBaselineOpen marks a non-terminal adoption baseline chunk.
	FederationAdoptionBaselineOpen = "open"
	// FederationAdoptionBaselineComplete marks the terminal adoption baseline chunk.
	FederationAdoptionBaselineComplete = "complete"
)

// FederationIngestEventEnvelope is the portable event shape accepted from a
// spoke. Source EventID is the spoke-local row cursor; local hub IDs and
// display-only short IDs are intentionally excluded.
type FederationIngestEventEnvelope struct {
	EventID           int64          `json:"event_id"`
	EventUID          string         `json:"event_uid"`
	OriginInstanceUID string         `json:"origin_instance_uid"`
	ProjectUID        string         `json:"project_uid"`
	ProjectName       string         `json:"project_name"`
	IssueUID          *string        `json:"issue_uid,omitempty"`
	RelatedIssueUID   *string        `json:"related_issue_uid,omitempty"`
	Type              string         `json:"type"`
	Actor             string         `json:"actor"`
	HLCPhysicalMS     int64          `json:"hlc_physical_ms"`
	HLCCounter        int64          `json:"hlc_counter"`
	ContentHash       string         `json:"content_hash"`
	Payload           jsontext.Value `json:"payload,omitempty"`
	CreatedAt         time.Time      `json:"created_at"`
}

// FederationIngestRefusedEvent describes one event withheld from a
// partial_not_enrolled push batch because an affected issue currently belongs
// to a project where the spoke lacks push enrollment with the same actor (or
// because the event depends on such a withheld event in the same batch).
type FederationIngestRefusedEvent struct {
	EventID  int64  `json:"event_id"`
	EventUID string `json:"event_uid"`
	Code     string `json:"code"`
	IssueUID string `json:"issue_uid,omitempty"`
	Message  string `json:"message"`
}

// FederationIngestEventsBody summarizes an accepted push batch. Duplicates are
// same-hash retries and still advance PushCursorEventID.
type FederationIngestEventsBody struct {
	Accepted          int   `json:"accepted"`
	Duplicates        int   `json:"duplicates"`
	PushCursorEventID int64 `json:"push_cursor_event_id"`
	// SupersededEventUIDs lists pushed adoption snapshots the hub did not
	// store because its project already holds the issue. The spoke deletes
	// them and takes the hub's state on its next pull.
	SupersededEventUIDs []string `json:"superseded_event_uids,omitempty"`
	// RefusedEvents lists events withheld from a partial_not_enrolled push
	// batch because an affected issue now belongs to an unenrolled project.
	// PushCursorEventID advances only through the contiguous non-refused prefix
	// (0 when the first event in the batch was refused).
	RefusedEvents []FederationIngestRefusedEvent `json:"refused_events,omitempty"`
}

// FederationIngestEventsResponse wraps FederationIngestEventsBody.
type FederationIngestEventsResponse struct {
	EventFeatures         string `header:"X-Kata-Event-Features"`
	RequiredEventFeatures string `header:"X-Kata-Required-Event-Features"`
	Body                  FederationIngestEventsBody
}

// ClaimActionRequest carries the shared path/header/body shape for
// claim/renew/release action routes.
type ClaimActionRequest struct {
	ProjectID     int64  `path:"project_id"`
	Ref           string `path:"ref"`
	Authorization string `header:"Authorization"`
	Body          ClaimActionBody
}

// ClaimActionBody describes the caller-controlled pieces of claim mutations.
// holder_instance_uid is intentionally absent; the daemon derives it from the
// resolved local or federation principal.
type ClaimActionBody struct {
	_                struct{} `json:"-" additionalProperties:"true"`
	Holder           string   `json:"holder,omitempty"`
	ClientKind       string   `json:"client_kind,omitempty"`
	ClaimKind        string   `json:"claim_kind,omitempty"`
	TTLSeconds       int64    `json:"ttl_seconds,omitempty,omitzero"`
	QueuedAgeSeconds int64    `json:"queued_age_seconds,omitempty,omitzero"`
	Purpose          string   `json:"purpose,omitempty"`
	Reason           string   `json:"reason,omitempty"`
	Actor            string   `json:"actor,omitempty"`
}

// ClaimStatusRequest reads the currently live claim for one issue.
type ClaimStatusRequest struct {
	ProjectID     int64  `path:"project_id"`
	Ref           string `path:"ref"`
	Authorization string `header:"Authorization"`
}

// ClaimActionResponse is returned by claim/renew/release/force_release.
type ClaimActionResponse struct {
	Body ClaimActionResponseBody
}

// ClaimActionResponseBody summarizes the arbitration result. Lease is the
// canonical federation name. Claim is a deprecated alias that has shipped in
// every public release since 0.5.0 and is published in api/openapi.yaml, so
// it cannot be removed without bumping APISchemaVersion (see
// internal/daemon/openapi.go). Producers set Lease and call
// MirrorDeprecatedClaimFields; consumers read Lease.
type ClaimActionResponseBody struct {
	Granted    bool              `json:"granted"`
	Pending    bool              `json:"pending,omitempty,omitzero"`
	RequestUID string            `json:"request_uid,omitempty"`
	Holder     ClaimPrincipalOut `json:"holder"`
	Lease      *IssueClaimOut    `json:"lease,omitempty"`
	Claim      *IssueClaimOut    `json:"claim,omitempty"`
	Event      *db.Event         `json:"event,omitempty"`
}

// MirrorDeprecatedClaimFields copies the canonical Lease field onto its
// deprecated Claim alias.
func (b *ClaimActionResponseBody) MirrorDeprecatedClaimFields() {
	b.Claim = b.Lease
}

// ClaimStatusResponse wraps ClaimStatusBody.
type ClaimStatusResponse struct {
	Body ClaimStatusBody
}

// ClaimStatusBody is the read-only claim status payload.
type ClaimStatusBody struct {
	TimedClaimActor string            `json:"timed_claim_actor,omitempty" doc:"Actor the hub assigns to a forwarded timed claim."`
	Held            bool              `json:"held"`
	Holder          ClaimPrincipalOut `json:"holder"`
	Lease           *IssueClaimOut    `json:"lease,omitempty"`
	Claim           *IssueClaimOut    `json:"claim,omitempty"`
	HubNow          time.Time         `json:"hub_now"`
}

// MirrorDeprecatedClaimFields copies the canonical Lease field onto its
// deprecated Claim alias. See ClaimActionResponseBody.
func (b *ClaimStatusBody) MirrorDeprecatedClaimFields() {
	b.Claim = b.Lease
}

// FederationBindingOut is the API-owned representation of a local federation
// binding. It avoids leaking Go field names from the storage type into JSON.
type FederationBindingOut struct {
	ProjectID            int64      `json:"project_id"`
	Role                 string     `json:"role"`
	HubURL               string     `json:"hub_url"`
	HubProjectID         int64      `json:"hub_project_id"`
	HubProjectUID        string     `json:"hub_project_uid"`
	ReplayHorizonEventID int64      `json:"replay_horizon_event_id"`
	PullCursorEventID    int64      `json:"pull_cursor_event_id"`
	PushEnabled          bool       `json:"push_enabled"`
	PushCursorEventID    int64      `json:"push_cursor_event_id"`
	Actor                string     `json:"actor,omitempty"`
	Enabled              bool       `json:"enabled"`
	CreatedAt            time.Time  `json:"created_at"`
	UpdatedAt            time.Time  `json:"updated_at"`
	LastSyncAt           *time.Time `json:"last_sync_at,omitempty"`
}

// LeaveFederationReplicaRequest tears down a local spoke replica. disposition
// is "detach" (default) or "archive"; force overrides the archive open-issue
// refusal. Confirm reserves room for a future "purge" disposition.
type LeaveFederationReplicaRequest struct {
	ProjectID int64  `path:"project_id"`
	Confirm   string `header:"X-Kata-Confirm"`
	Body      LeaveFederationReplicaRequestBody
}

// LeaveFederationReplicaRequestBody is the named request payload for the leave
// action. It is distinct from the LeaveFederationReplicaResultBody response
// type so the generated OpenAPI client sends disposition/force/actor on the
// request. The response schema must NOT be named "{operationID}Body": the
// oapi-codegen request-options Body field is hardcoded to that name, so a
// response component called LeaveFederationReplicaBody would shadow the request
// body and the generated client could not send force/actor.
type LeaveFederationReplicaRequestBody struct {
	Disposition string `json:"disposition,omitempty"` // "detach" | "archive"
	Force       bool   `json:"force,omitempty,omitzero"`
	Actor       string `json:"actor,omitempty"`
	// Preflight runs the same validation as the real call — spoke-role
	// refusal and the archive's open-issue check (honoring Force, with an
	// already-archived project passing as the resume) — without mutating
	// anything. Leave clients use it to verify archive eligibility BEFORE
	// the irreversible hub revoke. Advisory only: the authoritative check
	// stays inside RemoveProject's transaction.
	Preflight bool `json:"preflight,omitempty,omitzero"`
	// Prepare durably marks config-managed reconciliation as leaving and
	// waits for earlier enrollment or rotation calls to drain. Provider-backed
	// connections also stop local transport. It does not revoke, detach,
	// archive, or delete credentials.
	Prepare bool `json:"prepare,omitempty,omitzero"`
	// Abort releases the prepared leave named by PreparationID after it
	// stopped before local teardown, such as when the hub revoke failed, so
	// rebind and join work again without a daemon restart. Releasing an
	// unknown or already released preparation succeeds without changing
	// anything. It refuses with federation_leave_started when a durable leave
	// marker exists or teardown has begun; finish those leaves instead.
	Abort bool `json:"abort,omitempty,omitzero"`
	// PreparationID names the leave preparation. Abort requires the ID that
	// prepare used. A client should choose a random ID and send it with
	// prepare, so it can abort the preparation even if the prepare response
	// is lost; repeating prepare with the same ID holds the same preparation.
	// Without one, prepare picks an ID and returns it. Preflight and commit
	// refuse it.
	PreparationID string `json:"preparation_id,omitempty" maxLength:"128"`
}

// LeaveFederationReplicaResultBody reports the outcome of a leave.
type LeaveFederationReplicaResultBody struct {
	Project ProjectOut `json:"project"`
	// Detached is true only when this call deleted a federation binding;
	// false on an idempotent resume of an already-standalone project.
	Detached    bool   `json:"detached"`
	Disposition string `json:"disposition"`
	Archived    bool   `json:"archived,omitempty,omitzero"`
	// PendingEnrollment identifies a config-managed enrollment that may have
	// committed before local adoption. It omits the enrollment credential.
	PendingEnrollment *PendingFederationEnrollmentCleanup `json:"pending_enrollment,omitempty"`
	// PreparationID identifies the leave a prepare call prepared. Send it with
	// abort to release that leave if it stops before local teardown.
	PreparationID string `json:"preparation_id,omitempty"`
}

// PendingFederationEnrollmentCleanup gives leave clients the non-secret hub
// coordinates needed to revoke an interrupted config-managed enrollment.
type PendingFederationEnrollmentCleanup struct {
	// ProviderManaged means the daemon owns exact release through the saved
	// provider; clients must not attempt catalog-admin revocation.
	ProviderManaged bool   `json:"provider_managed,omitempty,omitzero"`
	HubURL          string `json:"hub_url"`
	HubProjectID    int64  `json:"hub_project_id"`
	HubProjectUID   string `json:"hub_project_uid"`
	AllowInsecure   bool   `json:"allow_insecure,omitempty,omitzero"`
}

// LeaveFederationReplicaResponse wraps LeaveFederationReplicaResultBody.
type LeaveFederationReplicaResponse struct {
	Body LeaveFederationReplicaResultBody
}

// FederationEmbeddingStatus describes a bounded portable-artifact inventory.
// States describe local reuse eligibility; no vectors or credentials are exposed.
type FederationEmbeddingStatus struct {
	Producer      *db.ProjectEmbeddingProducer        `json:"producer,omitempty"`
	State         string                              `json:"state"`
	Reason        string                              `json:"reason,omitempty" doc:"Why this daemon cannot generate for the project. producer_recipe_changed: this daemon is the selected producer, but its configured recipe differs from the selected recipe; select the producer again at the root. producer_unavailable: this daemon's last check as the selected producer failed; see last_error."`
	LastError     string                              `json:"last_error,omitempty" doc:"Last failed producer check on this daemon, such as an unreachable upstream hub or a missing federation credential."`
	ArtifactLimit int                                 `json:"artifact_limit"`
	Limited       bool                                `json:"limited"`
	Artifacts     []FederationEmbeddingArtifactStatus `json:"artifacts"`
}

// ArtifactCounts summarizes only the bounded retained inventory, not provider
// requests or billing. Limited inventories can omit older artifacts.
func (s *FederationEmbeddingStatus) ArtifactCounts() map[string]int {
	counts := make(map[string]int)
	for _, artifact := range s.Artifacts {
		counts[artifact.State]++
	}
	return counts
}

// DisplayFields supplies the common CLI/TUI labels. Each surface sanitizes
// these fields and applies its own terminal wrapping.
func (s *FederationEmbeddingStatus) DisplayFields() []string {
	fields := []string{"embedding: " + s.State}
	if s.Reason != "" {
		fields = append(fields, "embedding reason: "+s.Reason)
	}
	if s.LastError != "" {
		fields = append(fields, "embedding last error: "+s.LastError)
	}
	if s.Producer != nil {
		fields = append(fields, "embedding producer: "+s.Producer.ProducerInstanceUID,
			fmt.Sprintf("embedding recipe: %s / %d dimensions", s.Producer.Recipe.Model, s.Producer.Recipe.Dimensions))
	} else {
		fields = append(fields, "embedding producer: none")
	}
	counts := s.ArtifactCounts()
	fields = append(fields, fmt.Sprintf("embedding artifacts: generated=%d reused=%d incompatible=%d stored_unindexed=%d",
		counts["generated"], counts["reused"], counts["incompatible"], counts["stored_unindexed"]))
	inventory := fmt.Sprintf("embedding inventory: %d retained / %d limit", len(s.Artifacts), s.ArtifactLimit)
	if s.Limited {
		inventory += " (limited)"
	}
	return append(fields, inventory)
}

// FederationEmbeddingArtifactStatus describes retained artifact reuse or indexing state without vector bytes.
type FederationEmbeddingArtifactStatus struct {
	IssueUID string `json:"issue_uid"`
	Digest   string `json:"digest"`
	State    string `json:"state"`
	Reason   string `json:"reason,omitempty"`
}

// SetFederationSpokeNameRequest changes a hub-local label for an enrolled instance.
type SetFederationSpokeNameRequest struct {
	SpokeInstanceUID string `path:"spoke_instance_uid"`
	Body             struct {
		Name string `json:"name" minLength:"1" doc:"Lowercase spoke name: a letter, then up to 31 lowercase letters, digits or hyphens."`
	}
}

// ClearFederationSpokeNameRequest removes an enrolled instance's hub-local label.
type ClearFederationSpokeNameRequest struct {
	SpokeInstanceUID string `path:"spoke_instance_uid"`
}

// FederationSpokeNameOut confirms the current label without exposing a credential.
type FederationSpokeNameOut struct {
	SpokeInstanceUID string `json:"spoke_instance_uid"`
	SpokeName        string `json:"spoke_name,omitempty"`
}

// SetFederationSpokeNameResponse wraps the updated label.
type SetFederationSpokeNameResponse struct{ Body FederationSpokeNameOut }
