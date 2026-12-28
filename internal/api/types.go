// Package api defines the request/response DTOs for the kata daemon HTTP API.
package api //nolint:revive // package name "api" is fixed by Plan 1 §4 wire-types layout.

import (
	"cmp"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/commentref"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/transcript"
)

// CloseRetryProtocol marks a close request whose retry headers must be
// understood by the receiving daemon before it may mutate an issue.
const CloseRetryProtocol = "close-v1"

// PingResponse mirrors the cheapest liveness response.
type PingResponse struct {
	Body struct {
		OK      bool   `json:"ok"`
		Service string `json:"service"`
		Version string `json:"version"`
		PID     int    `json:"pid,omitempty,omitzero"`
	}
}

// HealthResponse mirrors /api/v1/health.
//
// SchemaVersion is the database/storage schema version (meta.schema_version);
// APISchemaVersion is the version stamped into the daemon's OpenAPI document,
// letting an external client detect the HTTP API contract it is talking to.
//
// APISchemaVersion is schema-optional (omitempty) on purpose: the field exists
// to detect version skew, so it must itself survive it. A client generated from
// a schema that carries this field still needs to parse the response of an older
// daemon that predates it — an absent value means "older than this field" rather
// than a parse failure. Current daemons always populate it.
type HealthResponse struct {
	Body struct {
		OK               bool                    `json:"ok"`
		DBPath           string                  `json:"db_path,omitempty"`
		SchemaVersion    int                     `json:"schema_version"`
		APISchemaVersion string                  `json:"api_schema_version,omitempty"`
		DefaultTimezone  string                  `json:"default_timezone,omitempty"`
		Version          string                  `json:"version"`
		Uptime           string                  `json:"uptime"`
		StartedAt        time.Time               `json:"started_at"`
		Embeddings       *EmbeddingsHealth       `json:"embeddings,omitempty"`
		DocbankConfig    *DocbankConfigHealth    `json:"docbank_config,omitempty"`
		Docbank          *DocbankHealth          `json:"docbank,omitempty"`
		FederationConfig *FederationConfigHealth `json:"federation_config,omitempty"`
		IdleShutdown     *IdleShutdownHealth     `json:"idle_shutdown,omitempty"`
		RootSigning      *RootSigningHealth      `json:"root_signing,omitempty"`
	}
}

// RootSigningHealth reports root projects whose signed writes this daemon
// cannot record because federation-root.key is missing, unreadable, or does
// not match their pin. The block is absent when every local pin is signable.
type RootSigningHealth struct {
	KeyFile    string   `json:"key_file,omitempty"`
	KeyLoaded  bool     `json:"key_loaded"`
	KeyProblem string   `json:"key_problem,omitempty"`
	Projects   []string `json:"projects"`
}

// IdleShutdownHealth advertises effective auto-start idle shutdown behavior. The
// entire block is absent when this daemon will not stop itself when idle.
type IdleShutdownHealth struct {
	Timeout  string     `json:"timeout"`
	State    string     `json:"state" enum:"armed,foreground,blocked,stopping"`
	Deadline *time.Time `json:"deadline,omitempty"`
}

// UILocalSessionRequest starts a browser session on a direct loopback listener.
type UILocalSessionRequest struct {
	ReturnPath string `json:"return_path"`
}

// UILoginRequest exchanges an existing daemon token for a browser session.
type UILoginRequest struct {
	Token      string `json:"token"`
	ReturnPath string `json:"return_path"`
}

// UISessionResponse contains the non-cookie half of browser authority plus
// the effective capabilities the SPA must honor.
type UISessionResponse struct {
	Session               string         `json:"session"`
	CSRF                  string         `json:"csrf"`
	ReturnPath            string         `json:"return_path"`
	Writable              bool           `json:"writable"`
	Updates               string         `json:"updates"`
	ActorPolicy           string         `json:"actor_policy"`
	Scope                 *TokenScopeOut `json:"scope,omitempty"`
	ExpiresAt             *time.Time     `json:"expires_at,omitempty"`
	AllowedActions        []string       `json:"allowed_actions,omitempty"`
	CloseRequiresEvidence bool           `json:"close_requires_evidence,omitempty,omitzero"`
	TokenAuditRead        bool           `json:"token_audit_read,omitempty,omitzero"`
}

// DocbankConfigHealth is separate from DocbankHealth because older clients
// treat a present docbank block without an OK credential as a key failure.
type DocbankConfigHealth struct {
	Configured bool   `json:"configured" doc:"Whether a Docbank integration is configured for this daemon."`
	State      string `json:"state" enum:"unconfigured,local,remote" doc:"Docbank configuration mode, independent of reachability."`
}

// DocbankHealth reports whether the daemon can resolve its Docbank API key.
// It is present only when [docbank] is configured, and it never contacts Docbank.
type DocbankHealth struct {
	// Not an enum: a generated DocbankHealthCredential would take the Missing/Ok
	// constant names from EmbeddingsHealthCredential in pkg/client.
	Credential       string `json:"credential" doc:"Docbank API key state, ok or missing; an advisory warning that does not change health.ok."`
	CredentialSource string `json:"credential_source,omitempty" doc:"Key source that failed: file or env:<NAME>; never the key value."`
	CredentialReason string `json:"credential_reason,omitempty" doc:"Why the key source cannot supply a key."`
}

// DocbankProbeResponse is the outcome of GET /api/v1/docbank/probe.
type DocbankProbeResponse struct {
	Body DocbankProbe
}

// DocbankProbe is the outcome of one authenticated read-only request the
// daemon makes to Docbank.
type DocbankProbe struct {
	Reachable   bool `json:"reachable" doc:"Whether Docbank answered the request."`
	KeyAccepted bool `json:"key_accepted" doc:"Whether Docbank accepted the daemon's key; false when it answered with an error status or was not reached."`
	HTTPStatus  int  `json:"http_status,omitempty,omitzero" doc:"Docbank's HTTP status when it answered with an error."`
}

// EmbeddingsHealth is the semantic-search reconciler's operator-visible state
// on the wire. It is present only when the daemon has embeddings configured;
// an absent block means semantic search is disabled. It mirrors
// daemon.ReconcilerHealth.
type EmbeddingsHealth struct {
	ErrorPresent     bool       `json:"error_present,omitempty,omitzero"`
	Credential       string     `json:"credential,omitempty" enum:"missing,rejected,ok" doc:"Embedding credential state; an advisory warning that does not change health.ok."`
	CredentialSource string     `json:"credential_source,omitempty" doc:"Selected credential source: inline, file, env:<NAME>, or none; never the key value."`
	CredentialReason string     `json:"credential_reason,omitempty" doc:"Readable missing or rejected credential reason, without provider response bodies."`
	LastError        string     `json:"last_error,omitempty" doc:"Sanitized credential rejection or built-in server setup failure; cleared after the next successful embedding call."`
	LastErrorAt      *time.Time `json:"last_error_at,omitempty" doc:"Time of the credential rejection or built-in server setup failure; cleared after the next successful embedding call."`
	Configured       bool       `json:"configured"`
	LastSuccessAt    *time.Time `json:"last_success_at,omitempty" doc:"Time of the last successful reconciliation, including cycles with no pending issues; query requests do not update it."`
	LastErrorStatus  int        `json:"last_error_status,omitempty,omitzero"`
	Embedded         int64      `json:"embedded"`
	Skipped          int64      `json:"skipped"`
	Backlog          int64      `json:"backlog"`
	RatePerSecond    *float64   `json:"rate_per_second,omitempty"`
	ETASeconds       *int64     `json:"eta_seconds,omitempty"`
	StartedAt        *time.Time `json:"started_at,omitempty"`
	LastProgressAt   *time.Time `json:"last_progress_at,omitempty"`
}

// FederationConfigHealth is the sanitized process-local convergence state for
// declarative federation mappings. It intentionally contains no mapping
// coordinates, actors, credentials, or remote diagnostics.
type FederationConfigHealth struct {
	Configured        int        `json:"configured"`
	Reconciled        int        `json:"reconciled"`
	Pending           int        `json:"pending"`
	Conflicted        int        `json:"conflicted"`
	LastAttemptAt     *time.Time `json:"last_attempt_at,omitempty"`
	LastSuccessAt     *time.Time `json:"last_success_at,omitempty"`
	LastErrorCategory string     `json:"last_error_category,omitempty"`
	LastErrorStatus   int        `json:"last_error_status,omitempty,omitzero"`
}

// InstanceResponse mirrors /api/v1/instance. Surfaces the local kata
// installation's stable identifier so a future spoke client can discover the
// peer it is connecting to. Version and SchemaVersion let the spoke decide
// whether it speaks the same wire and storage contracts before issuing
// further calls.
type InstanceResponse struct {
	Body struct {
		InstanceUID                      string         `json:"instance_uid"`
		Version                          string         `json:"version"`
		SchemaVersion                    int64          `json:"schema_version"`
		RelayProtocolVersion             int            `json:"relay_protocol_version,omitempty"`
		ProvenanceProtocolVersion        int            `json:"provenance_protocol_version,omitempty"`
		EmbeddingArtifactProtocolVersion int            `json:"embedding_artifact_protocol_version,omitempty"`
		WebUIContractVersion             string         `json:"web_ui_contract_version,omitempty"`
		WebUICapabilities                UICapabilities `json:"web_ui_capabilities"`
		IssuePublish                     bool           `json:"issue_publish"`
		IssueStatusSync                  bool           `json:"issue_status_sync"`
		IssueSubtreeTokens               bool           `json:"issue_subtree_tokens"`
		FederationSigningRequired        bool           `json:"federation_signing_required,omitempty" doc:"True when this daemon requires request signatures on its federation transport routes, so a bridge needs a signing source."`
		Auth                             AuthInfoOut    `json:"auth"`
	}
}

// AuthInfoOut is redacted request-auth metadata for the current request.
// It never includes bearer token plaintext or token hashes.
type AuthInfoOut struct {
	Kind                  string         `json:"kind"`
	Actor                 string         `json:"actor,omitempty"`
	Scope                 *TokenScopeOut `json:"scope,omitempty"`
	ExpiresAt             *time.Time     `json:"expires_at,omitempty"`
	Access                string         `json:"access,omitempty" enum:"read,write"`
	AllowedActions        []string       `json:"allowed_actions,omitempty"`
	CloseRequiresEvidence bool           `json:"close_requires_evidence,omitempty,omitzero"`
	TokenAuditRead        bool           `json:"token_audit_read,omitempty,omitzero"`
}

// TokenScopeOut is the immutable, redacted native grant attached to a token.
type TokenScopeOut struct {
	Kind         string `json:"kind" enum:"issue_subtree"`
	ProjectUID   string `json:"project_uid"`
	RootIssueUID string `json:"root_issue_uid"`
}

// TokenScopeIn is the strict request form of TokenScopeOut. Response objects
// remain additive for compatible clients, while credential creation rejects
// unknown policy fields rather than implying caller-defined permissions.
type TokenScopeIn struct {
	Kind         string `json:"kind" enum:"issue_subtree"`
	ProjectUID   string `json:"project_uid"`
	RootIssueUID string `json:"root_issue_uid"`
}

// CreateTokenRequest is POST /api/v1/tokens.
type CreateTokenRequest struct {
	Body struct {
		Actor            string        `json:"actor" required:"true"`
		Name             string        `json:"name,omitempty"`
		Scope            *TokenScopeIn `json:"scope,omitempty"`
		ExpiresInSeconds int64         `json:"expires_in_seconds,omitempty"`
		TeamUIDs         []string      `json:"team_uids,omitempty" maxItems:"256"`
		Access           string        `json:"access,omitempty" enum:"read,write"`
	}
}

// TokenOut is the redacted token metadata returned by token-admin endpoints.
type TokenOut struct {
	ID         int64          `json:"id"`
	Actor      string         `json:"actor"`
	Name       *string        `json:"name"`
	Scope      *TokenScopeOut `json:"scope,omitempty"`
	ExpiresAt  *time.Time     `json:"expires_at,omitempty"`
	CreatedAt  time.Time      `json:"created_at"`
	LastUsedAt *time.Time     `json:"last_used_at"`
	RevokedAt  *time.Time     `json:"revoked_at"`
	State      string         `json:"state" enum:"live,expired,revoked"`
	Access     string         `json:"access" enum:"read,write"`
}

// CreateTokenResponse returns the plaintext token exactly once.
type CreateTokenResponse struct {
	Body struct {
		Token     TokenOut `json:"token"`
		Plaintext string   `json:"plaintext"`
	}
}

// ListTokensResponse returns redacted token metadata.
type ListTokensResponse struct {
	Body struct {
		Tokens     []TokenOut `json:"tokens"`
		ObservedAt time.Time  `json:"observed_at"`
	}
}

// RevokeTokenRequest is POST /api/v1/tokens/{id}/actions/revoke.
type RevokeTokenRequest struct {
	ID int64 `path:"id" required:"true"`
}

// RevokeTokenResponse returns the revoked token and revocation event.
type RevokeTokenResponse struct {
	Body struct {
		Token TokenOut  `json:"token"`
		Event *db.Event `json:"event"`
	}
}

// ClaimPrincipalOut identifies the client tuple currently holding or
// requesting an issue claim.
type ClaimPrincipalOut struct {
	HolderInstanceUID string `json:"holder_instance_uid"`
	Holder            string `json:"holder"`
	ClientKind        string `json:"client_kind"`
}

// IssueClaimOut is the API-owned projection of db.IssueClaim.
type IssueClaimOut struct {
	ClaimUID          string     `json:"claim_uid"`
	ProjectID         int64      `json:"project_id"`
	IssueUID          string     `json:"issue_uid"`
	Holder            string     `json:"holder"`
	HolderInstanceUID string     `json:"holder_instance_uid"`
	ClientKind        string     `json:"client_kind"`
	Purpose           string     `json:"purpose"`
	ClaimKind         string     `json:"claim_kind"`
	AcquiredAt        time.Time  `json:"acquired_at"`
	ExpiresAt         *time.Time `json:"expires_at,omitempty"`
	ReleasedAt        *time.Time `json:"released_at,omitempty"`
	ReleaseReason     *string    `json:"release_reason,omitempty"`
	Revision          int64      `json:"revision"`
	UpdatedAt         time.Time  `json:"updated_at"`
}

// PendingClaimOut is the API-owned projection of an unresolved local pending
// claim request.
type PendingClaimOut struct {
	RequestUID        string     `json:"request_uid"`
	Holder            string     `json:"holder"`
	HolderInstanceUID string     `json:"holder_instance_uid"`
	ClientKind        string     `json:"client_kind"`
	ClaimKind         string     `json:"claim_kind"`
	TTLSeconds        *int64     `json:"ttl_seconds,omitempty"`
	Purpose           string     `json:"purpose,omitempty"`
	RequestedAt       time.Time  `json:"requested_at"`
	LastAttemptAt     *time.Time `json:"last_attempt_at,omitempty"`
	LastError         *string    `json:"last_error,omitempty"`
}

// ProjectStatsOut is the per-project aggregate returned by GET
// /api/v1/projects?include=stats. LastEventAt is the created_at of the project's
// newest event by id, or nil for zero events. Spec §7.2.
type ProjectStatsOut struct {
	Open        int        `json:"open"`
	Closed      int        `json:"closed"`
	LastEventAt *time.Time `json:"last_event_at"`
}

// ProjectOut is the API-shape of a project. Metadata carries the project's
// metadata JSON blob verbatim (e.g. {"area":"Personal"}) so consumers can
// read fields like `area` without a per-project follow-up fetch. The type
// is db.JSONBlob, which marshals on the wire as a raw JSON object — not as
// a JSON-encoded string.
type ProjectOut struct {
	ID        int64       `json:"id"`
	UID       string      `json:"uid"`
	Name      string      `json:"name"`
	Metadata  db.JSONBlob `json:"metadata"`
	Revision  int64       `json:"revision"`
	Active    bool        `json:"active"`
	CreatedAt time.Time   `json:"created_at"`
	DeletedAt *time.Time  `json:"deleted_at,omitempty"`

	// Stats is populated only when the request carries ?include=stats.
	// Wired in Task 3.
	Stats *ProjectStatsOut `json:"stats,omitempty"`

	// Aliases is populated only when the request carries ?include=aliases.
	Aliases []db.ProjectAlias `json:"aliases,omitzero"`
}

// ResolveProjectRequest is POST /api/v1/projects/resolve.
//
// Inputs are tried in priority order:
//
//  1. Alias: path-free alias-first lookup. The daemon resolves by
//     alias.identity; on miss it falls back to Name (if supplied) and
//     attaches the alias on first-seen. Resolve is strict — the daemon
//     never creates a project on alias miss, so a git-only client whose
//     alias is unregistered gets a 404 (run "kata init").
//  2. Name (without Alias): strict path-free name lookup.
//  3. StartPath: legacy local-daemon flow that walks the daemon's
//     filesystem from the client-supplied path. Only useful when the
//     client and daemon share a filesystem.
type ResolveProjectRequest struct {
	Body struct {
		Name      string      `json:"name,omitempty" doc:"project name; required for first-seen alias attach"`
		Alias     *AliasInput `json:"alias,omitempty" doc:"client-derived alias metadata; daemon resolves alias first, then falls back to name"`
		StartPath string      `json:"start_path,omitempty" doc:"absolute path to resolve from (daemon-side filesystem); legacy local-only fallback"`
	}
}

// ReadProjectByNameRequest selects an existing project by name.
type ReadProjectByNameRequest struct {
	Name string `query:"name" required:"true" doc:"project name"`
}

// ProjectResolveBody is the JSON body field of a successful resolve response.
type ProjectResolveBody struct {
	Project       ProjectOut      `json:"project"`
	Alias         db.ProjectAlias `json:"alias"`
	WorkspaceRoot string          `json:"workspace_root,omitempty"`
}

// ResolveProjectResponse wraps ProjectResolveBody.
type ResolveProjectResponse struct {
	Body ProjectResolveBody
}

// AliasInput is the alias metadata a remote client can supply during
// path-free init so the daemon attaches/reassigns the alias without
// stat'ing the client's workspace. Mirrors config.AliasInfo on the
// wire.
type AliasInput struct {
	Identity string `json:"identity" doc:"alias identity (normalized git remote or local://<abs>)"`
	Kind     string `json:"kind" doc:"\"git\" or \"local\""`
}

// InitProjectRequest is POST /api/v1/projects (used by `kata init`).
//
// Two modes:
//
// Supply start_path, name, or alias metadata. A local alias without name needs name_candidates.
type InitProjectRequest struct {
	Body struct {
		StartPath      string      `json:"start_path,omitempty" doc:"absolute path on the daemon's filesystem; omit for path-free init"`
		Name           string      `json:"name,omitempty" doc:"project name; when start_path is empty it may be omitted only if alias metadata is supplied"`
		Replace        bool        `json:"replace,omitempty,omitzero"`
		Reassign       bool        `json:"reassign,omitempty,omitzero"`
		Alias          *AliasInput `json:"alias,omitempty" doc:"client-derived alias metadata; only honored when start_path is empty"`
		NameCandidates []string    `json:"name_candidates,omitempty" doc:"client-derived project names for a local alias, shortest first; path-free init without name takes the first available one"`
		Actor          string      `json:"actor,omitempty"`
	}
}

// ImportGitHubProjectRequest starts inbound sync for a GitHub repository.
type ImportGitHubProjectRequest struct {
	Body struct {
		Repository string `json:"repository"`
		Actor      string `json:"actor,omitempty"`
	}
}

// InitProjectResponse uses ProjectResolveBody plus a "created" flag.
type InitProjectResponse struct {
	Body struct {
		ProjectResolveBody
		Created bool   `json:"created"`
		Warning string `json:"warning,omitempty"`
	}
}

// ListProjectsResponse is GET /api/v1/projects.
type ListProjectsResponse struct {
	Body struct {
		Projects []ProjectOut `json:"projects"`
	}
}

// ShowProjectResponse is GET /api/v1/projects/{id}.
type ShowProjectResponse struct {
	Body struct {
		Project ProjectOut        `json:"project"`
		Aliases []db.ProjectAlias `json:"aliases"`
	}
}

// RenameProjectRequest is PATCH /api/v1/projects/{id}.
type RenameProjectRequest struct {
	ProjectID int64 `path:"project_id" required:"true"`
	Body      struct {
		Name  string `json:"name" required:"true"`
		Actor string `json:"actor,omitempty"`
	}
}

// MergeProjectRequest is POST /api/v1/projects/{id}/merge.
type MergeProjectRequest struct {
	ProjectID int64 `path:"project_id" required:"true"`
	Body      struct {
		SourceProjectID int64  `json:"source_project_id" required:"true"`
		TargetName      string `json:"target_name,omitempty"`
		Actor           string `json:"actor,omitempty"`
	}
}

// MergeShortIDExtension is the API projection of db.ShortIDExtension: one
// source-side issue whose short_id was auto-extended during merge to break a
// collision with an existing target-side short_id. UID is stable across the
// shift; PreMergeShortID is the value the issue carried on the source
// project, PostMergeShortID is the value it now carries on the target.
type MergeShortIDExtension struct {
	UID              string `json:"uid"`
	PreMergeShortID  string `json:"pre_merge_short_id"`
	PostMergeShortID string `json:"post_merge_short_id"`
}

// MergeProjectResultOut summarizes a completed project merge using
// the API-owned ProjectOut projection. Mirrors db.ProjectMergeResult
// but routes Source and Target through the projection so the wire
// shape doesn't depend on internal db.Project fields.
//
// ShortIDExtensions reports source-side issues whose short_id was extended
// during the merge to break a collision with an existing target-side
// short_id (spec §9.4); omitted when no extensions ran.
type MergeProjectResultOut struct {
	Source            ProjectOut              `json:"source"`
	Target            ProjectOut              `json:"target"`
	IssuesMoved       int64                   `json:"issues_moved"`
	AliasesMoved      int64                   `json:"aliases_moved"`
	EventsMoved       int64                   `json:"events_moved"`
	PurgeLogsMoved    int64                   `json:"purge_logs_moved"`
	ShortIDExtensions []MergeShortIDExtension `json:"short_id_extensions,omitempty"`
}

// MergeProjectResponse summarizes a completed project merge.
type MergeProjectResponse struct {
	Body MergeProjectResultOut
}

// ProjectTarget selects a mutation's project by local numeric ID or name.
// Alias headers use the same alias-first resolution as the resolve endpoint.
type ProjectTarget struct {
	ProjectSelector  string `path:"project_id" required:"true" doc:"Numeric project ID or name:<project name>; name: alone requires an alias"`
	ProjectAlias     string `header:"X-Kata-Project-Alias" doc:"Workspace alias identity; requires a name: selector"`
	ProjectAliasKind string `header:"X-Kata-Project-Alias-Kind" doc:"Workspace alias kind; required with X-Kata-Project-Alias"`
	ProjectID        int64  `json:"-" hidden:"true"`
}

// Target provides the mutable target shared by issue mutation requests.
func (p *ProjectTarget) Target() *ProjectTarget { return p }

// ProjectNameHeader carries the canonical name selected for a mutation.
type ProjectNameHeader struct {
	ProjectName string `header:"X-Kata-Project-Name" doc:"Canonical project name"`
}

// SetProjectName records the canonical project selected by the daemon.
func (p *ProjectNameHeader) SetProjectName(name string) { p.ProjectName = name }

// LookalikeOptionsAPIVersion is the first daemon API whose issue create
// accepts lookalike_body, lookalike_exclude_labels and lookalikes.
const LookalikeOptionsAPIVersion = "0.152.0"

// CreateIssueRequest is POST /api/v1/projects/{id}/issues.
//
// IdempotencyKey is read from the Idempotency-Key HTTP header (spec §4.4).
// Body.ForceNew bypasses look-alike soft-block but is overridden by an
// idempotent match (idempotency wins per spec §3.7).
type CreateIssueRequest struct {
	Surface string `header:"X-Kata-Surface" doc:"Client interface for action telemetry (web, tui, or cli); other values are ignored."`
	ProjectTarget
	IdempotencyKey string `header:"Idempotency-Key"`
	Body           struct {
		Actor    string                  `json:"actor,omitempty"`
		Title    string                  `json:"title" required:"true"`
		Body     string                  `json:"body,omitempty"`
		Owner    *string                 `json:"owner,omitempty"`
		Priority *int64                  `json:"priority,omitempty"`
		Labels   []string                `json:"labels,omitempty"`
		Links    []CreateInitialLinkBody `json:"links,omitempty"`
		ForceNew bool                    `json:"force_new,omitempty,omitzero"`
		// The look-alike fields tune the look-alike check and do not change
		// the created issue, so they stay out of the idempotency fingerprint.
		LookalikeBody          string   `json:"lookalike_body,omitempty" enum:"ignore," doc:"ignore: the body is fixed client text, so the look-alike check compares titles only."`
		LookalikeExcludeLabels []string `json:"lookalike_exclude_labels,omitempty" doc:"Issues carrying any of these labels are left out of the look-alike check."`
		Lookalikes             string   `json:"lookalikes,omitempty" enum:"report," doc:"report: create the issue and return look-alikes in the response instead of refusing with duplicate_candidates."`
		// Metadata is optional initial issue metadata. Keys are validated
		// against metadata.IssueRegistry (reserved keys through their type
		// validator; unknown keys pass opaquely). JSON null values are
		// rejected — there is nothing to clear at creation. On idempotent
		// replay this field is ignored (the stored issue is returned as-is).
		Metadata JSONRawMap `json:"metadata,omitempty"`
	}
}

// CreateInitialLinkBody is one entry in CreateIssueRequest.Body.Links.
//
// ToRef is a short_id, qualified short_id ("kata#abc4"), or a 26-char ULID;
// the daemon resolves it to the target issue at request time. Default
// direction: the new issue is the link's "from" side (e.g. for type=blocks
// the new issue blocks ToRef). Incoming applies only to type=blocks: when
// true the link runs from ToRef to the new issue (i.e. the new issue is
// blocked by ToRef). ToProjectUID optionally pins the resolved target to an
// immutable project identity inside the create transaction. type=parent
// rejects Incoming=true with 400 validation (there is no inverse parent form;
// the child files the link via type=parent). type=related ignores Incoming —
// the edge is symmetric.
type CreateInitialLinkBody struct {
	Type         string `json:"type" enum:"parent,blocks,related"`
	ToRef        string `json:"to_ref"`
	ToProjectUID string `json:"to_project_uid,omitempty"`
	Incoming     bool   `json:"incoming,omitempty,omitzero"`
}

// MutationResponse is the standard mutation envelope (§4.5). OriginalEvent is
// non-nil only on idempotent reuse — the issue.created event row of the prior
// creation, so clients can correlate the reuse to the original mutation.
type MutationResponse struct {
	ProjectNameHeader
	Body struct {
		Issue         db.Issue             `json:"issue"`
		Event         *db.Event            `json:"event"`
		OriginalEvent *db.Event            `json:"original_event,omitempty"`
		Changed       bool                 `json:"changed"`
		Reused        bool                 `json:"reused,omitzero"`
		ParentReady   *IssueRef            `json:"parent_ready,omitempty" doc:"Open parent with no open children after this close; set only by close."`
		Successor     *IssueRef            `json:"successor,omitempty" doc:"Open issue that replaces the closed one; set only by a close or close preview that also returns unblocked."`
		Unblocked     []IssueRef           `json:"unblocked,omitempty" doc:"Other open issues this close leaves with no open blocker; set only by a close or close preview."`
		Lookalikes    []LookalikeCandidate `json:"lookalikes,omitempty" doc:"Look-alike issues found for a create sent with lookalikes=report; set only by create."`
	}
}

// LookalikeCandidate is an existing issue the create look-alike check matched.
type LookalikeCandidate struct {
	IssueRef
	Score      float64 `json:"score" doc:"Similarity from 0 to 1. An issue matches at 0.7 or more; an exact_title match can score less."`
	ExactTitle bool    `json:"exact_title" doc:"True when the same-title rule matched; the CLI reference defines it."`
	// Metadata must keep the key "metadata": the scoped response transformer
	// projects notify.* slots under that key, error envelopes included. An
	// embedded host that applies its own access rules gets none of the
	// fields below: empty metadata and labels, the rest omitted.
	ClosedReason *string     `json:"closed_reason,omitempty"`
	Owner        *string     `json:"owner,omitempty"`
	Metadata     db.JSONBlob `json:"metadata"`
	Labels       []string    `json:"labels"`
	Holder       string      `json:"holder,omitempty" doc:"Holder of the issue's live lease in a hub or spoke project."`
	CloseMessage string      `json:"close_message,omitempty" doc:"First 160 characters of the close message; omitted for issue-scoped, project-restricted and embedded-host callers."`
}

// ListIssuesRequest is GET /api/v1/projects/{id}/issues. Priority and
// MaxPriority are decoded as strings so the absent-vs-zero distinction
// survives Huma's query parsing (which forbids pointer query types). Empty
// string means no filter; otherwise parsed as 0..4.
type ListIssuesRequest struct {
	Cursor       string `query:"cursor,omitempty" doc:"Opaque next_cursor from a matching stable-order page"`
	IncludeTotal bool   `query:"include_total,omitempty" doc:"Count all matching issues, ignoring cursor and limit"`
	Compact      bool   `query:"compact,omitempty" doc:"Leave out issue bodies and keep only the metadata keys meta filters name, so a large issue cannot make the page too large to read"`
	OmitBody     bool   `query:"omit_body,omitempty" doc:"Leave out issue bodies while keeping metadata whole"`

	ProjectID     int64    `path:"project_id" required:"true"`
	Status        string   `query:"status,omitempty" enum:"open,closed,"`
	Priority      string   `query:"priority,omitempty" doc:"exact priority filter (0..4 or none for unset); empty = no filter"`
	MaxPriority   string   `query:"max_priority,omitempty" doc:"include only priority <= this value (0..4), excluding unset; empty = no filter"`
	Limit         int      `query:"limit,omitempty"`
	Sort          string   `query:"sort,omitempty" enum:"oldest,created," doc:"oldest = creation ascending; created = creation descending; both use id as tie-breaker; empty preserves the route default"`
	Unowned       bool     `query:"unowned,omitempty"`
	Owner         string   `query:"owner,omitempty"`
	Labels        []string `query:"label,explode"`
	ExcludeLabels []string `query:"exclude_label,explode"`
	// Meta is a repeatable metadata filter. Each entry is "key" (key present
	// in top-level metadata) or "key=value" (the key's JSON string value
	// equals value); split on the FIRST "=". Multiple entries AND together.
	// An empty key is a validation error.
	Meta []string `query:"meta,explode"`
}

// ListAllIssuesRequest is GET /api/v1/issues — the cross-project list. The
// optional project_id query param narrows to a single project for callers
// that want one trip through this surface; omit it for the all-projects feed.
// Priority/MaxPriority are encoded the same way as ListIssuesRequest.
type ListAllIssuesRequest struct {
	ProjectIDs []int64 `query:"project_ids,explode" doc:"Restrict to these positive project IDs; mutually exclusive with project_id"`

	Cursor       string `query:"cursor,omitempty" doc:"Opaque next_cursor from a matching stable-order page"`
	IncludeTotal bool   `query:"include_total,omitempty" doc:"Count all matching issues, ignoring cursor and limit"`
	Compact      bool   `query:"compact,omitempty" doc:"Leave out issue bodies and keep only the metadata keys meta filters name, so a large issue cannot make the page too large to read"`
	OmitBody     bool   `query:"omit_body,omitempty" doc:"Leave out issue bodies while keeping metadata whole"`

	ProjectID     int64    `query:"project_id,omitempty"`
	Status        string   `query:"status,omitempty" enum:"open,closed,"`
	Priority      string   `query:"priority,omitempty" doc:"exact priority filter (0..4 or none for unset); empty = no filter"`
	MaxPriority   string   `query:"max_priority,omitempty" doc:"include only priority <= this value (0..4), excluding unset; empty = no filter"`
	Limit         int      `query:"limit,omitempty"`
	Sort          string   `query:"sort,omitempty" enum:"oldest,created," doc:"oldest = creation ascending; created = creation descending; both use id as tie-breaker; empty preserves the route default"`
	Unowned       bool     `query:"unowned,omitempty"`
	Owner         string   `query:"owner,omitempty"`
	Labels        []string `query:"label,explode"`
	ExcludeLabels []string `query:"exclude_label,explode"`
	Meta          []string `query:"meta,explode"`

	// Deprecated query params kept on the struct only to surface a 400 if a
	// stale client still sends them — the daemon used to honor view= /
	// area= / offset= and the X-Kata-Client-TZ header for server-computed
	// named views (today/upcoming/inbox/someday/anytime/logbook). Views were
	// removed; consumers now assemble them client-side from the unfiltered
	// /api/v1/issues + /api/v1/projects responses. Silently ignoring these
	// params would let stale clients get plausible-but-wrong results.
	DeprecatedView     string `query:"view,omitempty" hidden:"true" doc:"REMOVED — assemble views client-side"`
	DeprecatedArea     string `query:"area,omitempty" hidden:"true" doc:"REMOVED — filter by project.metadata.area client-side"`
	DeprecatedOffset   string `query:"offset,omitempty" hidden:"true" doc:"REMOVED — view pagination is consumer-side"`
	DeprecatedClientTZ string `header:"X-Kata-Client-TZ" hidden:"true" doc:"REMOVED — compute today_local on the consumer"`
}

// IssueOut is the wire projection of one row in ListIssuesResponse.
// It embeds db.Issue (every persistence column flattens to the top
// level on JSON marshal — including UID and ShortID) and adds row
// metadata the daemon hydrates from relationship tables: labels,
// parent/child summary, outgoing blocker edges, and the rendered
// QualifiedID ("<project>#<short_id>") for human-facing displays.
// Kept separate from db.Issue so the persistence struct stays free of
// wire-only state; rolling labels into db.Issue would force every db
// query path to know whether labels were hydrated, which they aren't
// (LabelsByIssue / LabelsByIssues are explicit calls).
//
// Blocks/BlockedBy/Related carry structured LinkPeer entries (UID +
// short_id + project + qualified_id) so callers can correlate across
// short_id cutovers and project boundaries without a follow-up join.
//
// omitempty drops the field on rows with no labels so the wire
// payload doesn't carry an empty array per row on label-sparse
// projects.
type IssueOut struct {
	WebURL string `json:"web_url,omitempty" doc:"Browser URL for this issue in the owning daemon."`
	db.Issue
	QualifiedID string          `json:"qualified_id"`
	Labels      []string        `json:"labels,omitempty"`
	Parent      *LinkPeer       `json:"parent,omitempty"`
	ChildCounts *db.ChildCounts `json:"child_counts,omitempty"`
	Blocks      []LinkPeer      `json:"blocks,omitempty"`
	BlockedBy   []LinkPeer      `json:"blocked_by,omitempty"`
	Related     []LinkPeer      `json:"related,omitempty"`
	// Blocked reports whether this issue is actively blocked per the ready
	// predicate: at least one open blocker in a non-archived project. It is
	// server-computed display state, distinct from BlockedBy which carries
	// the full (policy-free) set of blocker relationship edges.
	Blocked   bool      `json:"blocked,omitempty,omitzero"`
	Successor *IssueRef `json:"successor,omitempty" doc:"For an issue closed as duplicate or superseded: the issue its close names, when the caller may see it."`
	// ScheduledOnDate and DeadlineOnDate are the issue's planning dates as
	// calendar dates, resolved by the same rule as the browser snapshot.
	ScheduledOnDate string `json:"scheduled_on_date,omitempty" doc:"scheduled_on as a YYYY-MM-DD calendar date; date-only values keep their written date; other values use their saved zone, then the issue timezone, then (for a recurring occurrence without one) the recurrence timezone, then the daemon timezone, then UTC; omitted when scheduled_on is absent or unreadable."`
	DeadlineOnDate  string `json:"deadline_on_date,omitempty" doc:"deadline_on as a YYYY-MM-DD calendar date; date-only values keep their written date; other values use their saved zone, then the issue timezone, then the daemon timezone, then UTC; omitted when deadline_on is absent or unreadable."`
	// Oversized marks a compact row too large to send whole. It then carries
	// only the issue's identity and status.
	Oversized bool `json:"oversized,omitempty,omitzero" doc:"Set on a compact row too large to send whole; the row then carries only the issue's identity and status."`
}

// PageMetadata distinguishes terminal pages from bounded discovery results.
type PageMetadata struct {
	NextCursor string `json:"next_cursor,omitempty"`
	Complete   bool   `json:"complete"`
	Truncated  bool   `json:"truncated"`
	Total      *int64 `json:"total,omitempty"`
}

// ListIssuesResponse is the list payload. Plan 8 commit 5b: each row
// is now an IssueOut (db.Issue + Labels) so the TUI list view can
// render label chips without an extra fetch per row.
type ListIssuesResponse struct {
	Body struct {
		PageMetadata

		Issues []IssueOut `json:"issues"`
	}
}

// ListGlobalIssueOut is one cross-project list row. ProjectName is explicit
// so structured clients do not need to split QualifiedID to recover scope.
type ListGlobalIssueOut struct {
	IssueOut
	ProjectName string `json:"project_name"`
}

// ListAllIssuesResponse is the cross-project list response.
type ListAllIssuesResponse struct {
	Body struct {
		PageMetadata

		Issues []ListGlobalIssueOut `json:"issues"`
	}
}

// IssueRef is the compact issue identity used for relationship context. UID is
// canonical; ShortID and QualifiedID are display projections rendered at the
// API boundary.
type IssueRef struct {
	UID         string `json:"uid"`
	ShortID     string `json:"short_id"`
	QualifiedID string `json:"qualified_id"`
	Title       string `json:"title"`
	Status      string `json:"status"`
}

// ShowIssueRequest is GET /api/v1/projects/{id}/issues/{ref}. Ref accepts a
// short_id (e.g. "abc4"), a qualified short_id (e.g. "kata#abc4"), or a
// 26-char ULID; the daemon's path resolver picks the matching column.
// IncludeDeleted=true allows fetching soft-deleted issues; default returns 404
// for them.
type CommentSelectors struct {
	Thread  string `query:"thread,omitempty"`
	Inbound string `query:"inbound,omitempty"`
	Kind    string `query:"kind,omitempty" enum:"reply,confirm,refute,supersede"`
	Since   string `query:"since,omitempty"`
}

// CommentOut adds authorized graph annotations to a persisted comment.
type CommentOut = commentref.Record

type ShowIssueRequest struct {
	CommentSelectors
	ProjectID      int64  `path:"project_id" required:"true"`
	Ref            string `path:"ref" required:"true"`
	IncludeDeleted bool   `query:"include_deleted,omitempty"`
}

// ShowIssueByUIDRequest is GET /api/v1/issues/{uid}. UID is globally unique
// across projects, so the route does not need a project path segment.
type ShowIssueByUIDRequest struct {
	CommentSelectors
	UID            string `path:"uid" required:"true"`
	IncludeDeleted bool   `query:"include_deleted,omitempty"`
}

// ReachableGraphRequest is GET /api/v1/projects/{id}/issues/{ref}/graph.
// Depth accepts "full" or a bounded hop count. HideDone excludes closed
// non-source issues from traversal and output when callers want an active-work
// graph.
type ReachableGraphRequest struct {
	ProjectID int64  `path:"project_id" required:"true"`
	Ref       string `path:"ref" required:"true"`
	Depth     string `query:"depth,omitempty" doc:"full or a bounded hop count such as 1, 2, or 3"`
	HideDone  bool   `query:"hide_done,omitempty"`
}

// ReachableGraphNode is the canonical issue node returned by the reachable
// graph endpoint. It intentionally carries issue data and stable display refs,
// not frontend layout state.
type ReachableGraphNode struct {
	db.Issue
	QualifiedID string `json:"qualified_id"`
}

// Compare orders graph nodes by stable issue UID for deterministic graph
// payloads independent of insertion or query order.
func (n ReachableGraphNode) Compare(other ReachableGraphNode) int {
	return cmp.Compare(n.UID, other.UID)
}

// ReachableGraphEdge is a canonical directed relationship edge. Parent edges
// are oriented parent -> child even though storage records child -> parent;
// blocks edges are blocker -> blocked; related edges use storage-canonical
// endpoint order. Layout=false means the edge remains part of the graph for
// rendering/highlighting but can be omitted from layout force calculations.
type ReachableGraphEdge struct {
	FromUID string `json:"from_uid"`
	ToUID   string `json:"to_uid"`
	Kind    string `json:"kind" enum:"parent,blocks,related"`
	Layout  bool   `json:"layout"`
}

// Compare orders graph edges by relationship kind and stable endpoint UIDs.
func (e ReachableGraphEdge) Compare(other ReachableGraphEdge) int {
	if n := cmp.Compare(e.Kind, other.Kind); n != 0 {
		return n
	}
	if n := cmp.Compare(e.FromUID, other.FromUID); n != 0 {
		return n
	}
	return cmp.Compare(e.ToUID, other.ToUID)
}

// ReachableGraphUnresolvedRef records a link endpoint that could not be
// materialized into a node. Normal kata mutations prevent this; the field is
// still part of the canonical response so clients can tolerate imported,
// federated, or manually repaired databases without dropping references.
type ReachableGraphUnresolvedRef struct {
	UID      string `json:"uid"`
	Side     string `json:"side" enum:"from,to"`
	Kind     string `json:"kind" enum:"parent,blocks,related"`
	OtherUID string `json:"other_uid"`
}

// Compare orders unresolved graph endpoints by the missing UID, then the
// relationship metadata that explains how the reference was discovered.
func (r ReachableGraphUnresolvedRef) Compare(other ReachableGraphUnresolvedRef) int {
	if n := cmp.Compare(r.UID, other.UID); n != 0 {
		return n
	}
	if n := cmp.Compare(r.Kind, other.Kind); n != 0 {
		return n
	}
	if n := cmp.Compare(r.Side, other.Side); n != 0 {
		return n
	}
	return cmp.Compare(r.OtherUID, other.OtherUID)
}

// ReachableGraphResponse is the graph payload for one source issue.
type ReachableGraphResponse struct {
	Body struct {
		SourceUID      string                        `json:"source_uid"`
		Depth          string                        `json:"depth"`
		HideDone       bool                          `json:"hide_done"`
		Nodes          []ReachableGraphNode          `json:"nodes"`
		Edges          []ReachableGraphEdge          `json:"edges"`
		UnresolvedRefs []ReachableGraphUnresolvedRef `json:"unresolved_refs"`
	}
}

// ShowIssueOut is the issue record inside ShowIssueResponseBody. It embeds
// db.Issue and adds Labels as plain strings, matching IssueOut.labels so a
// reader can use .issue.labels on both list rows and show. Unlike IssueOut,
// the key is always present ([] when the issue has no labels) so a reader can
// tell "no labels" from a missing field. The top-level Labels array keeps the
// author and timestamp detail.
type ShowIssueOut struct {
	db.Issue
	Labels          []string  `json:"labels"`
	Successor       *IssueRef `json:"successor,omitempty" doc:"For an issue closed as duplicate or superseded: the issue its close names, when the caller may see it."`
	ScheduledOnDate string    `json:"scheduled_on_date,omitempty" doc:"scheduled_on as a YYYY-MM-DD calendar date; date-only values keep their written date; other values use their saved zone, then the issue timezone, then (for a recurring occurrence without one) the recurrence timezone, then the daemon timezone, then UTC; omitted when scheduled_on is absent or unreadable."`
	DeadlineOnDate  string    `json:"deadline_on_date,omitempty" doc:"deadline_on as a YYYY-MM-DD calendar date; date-only values keep their written date; other values use their saved zone, then the issue timezone, then the daemon timezone, then UTC; omitted when deadline_on is absent or unreadable."`
}

// ShowIssueResponse is the per-issue read payload (Plan 2: + links, + labels).
type ShowIssueResponse struct {
	Body ShowIssueResponseBody
}

// ShowIssueResponseBody is the show-issue payload. The Claim* fields are
// deprecated aliases of the canonical Lease* fields; see
// MirrorDeprecatedClaimFields. The type name is load-bearing: Huma publishes
// this component as "ShowIssueResponseBody", so renaming the Go type renames
// the published component and breaks every generated client.
type ShowIssueResponseBody struct {
	TimedClaimActor     string              `json:"timed_claim_actor,omitempty" doc:"Actor the hub assigns to a forwarded timed claim, when known."`
	CloseEvidence       []RetainedEvidence  `json:"close_evidence,omitzero"`
	CloseEventUID       string              `json:"close_event_uid,omitempty"`
	Verification        *db.Verification    `json:"verification,omitempty"`
	WebURL              string              `json:"web_url,omitempty" doc:"Browser URL for this issue in the owning daemon."`
	Issue               ShowIssueOut        `json:"issue"`
	Comments            []CommentOut        `json:"comments"`
	CommentsTruncated   bool                `json:"comments_truncated,omitempty"`
	Links               []LinkOut           `json:"links"`
	Labels              []db.IssueLabel     `json:"labels"`
	Parent              *IssueRef           `json:"parent,omitempty"`
	Children            []IssueOut          `json:"children,omitempty"`
	Claim               *IssueClaimOut      `json:"claim,omitempty"`
	Lease               *IssueClaimOut      `json:"lease,omitempty"`
	PendingClaims       []PendingClaimOut   `json:"pending_claims,omitempty"`
	PendingLeases       []PendingClaimOut   `json:"pending_leases,omitempty"`
	ClaimHubNow         *time.Time          `json:"claim_hub_now,omitempty"`
	LeaseHubNow         *time.Time          `json:"lease_hub_now,omitempty"`
	ClaimViolations     []ClaimViolationOut `json:"claim_violations,omitempty"`
	LeaseViolations     []ClaimViolationOut `json:"lease_violations,omitempty"`
	ClaimViolationCount *int64              `json:"claim_violation_count,omitempty"`
	LeaseViolationCount *int64              `json:"lease_violation_count,omitempty"`
}

// MirrorDeprecatedClaimFields copies the canonical Lease* fields onto their
// deprecated Claim* aliases. Producers set only the Lease* fields and call
// this once; that is the whole enforcement of an invariant the struct itself
// cannot express — five independent pairs that must never disagree. See the
// deprecation note on ClaimActionResponseBody for why both spellings stay on
// the wire.
func (b *ShowIssueResponseBody) MirrorDeprecatedClaimFields() {
	b.Claim = b.Lease
	b.PendingClaims = b.PendingLeases
	b.ClaimHubNow = b.LeaseHubNow
	b.ClaimViolations = b.LeaseViolations
	b.ClaimViolationCount = b.LeaseViolationCount
}

// ClaimViolationOut is the canonical Phase 4 claim violation display shape.
type ClaimViolationOut struct {
	EventID                    int64     `json:"event_id"`
	EventUID                   string    `json:"event_uid"`
	IssueUID                   string    `json:"issue_uid"`
	ShortID                    string    `json:"short_id,omitempty"`
	OffendingEventUID          string    `json:"offending_event_uid,omitempty"`
	OffendingEventType         string    `json:"offending_event_type,omitempty"`
	OffendingOriginInstanceUID string    `json:"offending_origin_instance_uid,omitempty"`
	Actor                      string    `json:"actor,omitempty"`
	Reason                     string    `json:"reason,omitempty"`
	At                         time.Time `json:"at"`
}

// EditIssueRequest is PATCH /api/v1/projects/{id}/issues/{ref}.
type EditIssueRequest struct {
	ProjectTarget
	Ref     string `path:"ref" required:"true"`
	IfMatch string `header:"If-Match"`
	Body    struct {
		Actor         string      `json:"actor,omitempty"`
		Title         *string     `json:"title,omitempty"`
		Body          *string     `json:"body,omitempty"`
		Owner         *string     `json:"owner,omitempty"`
		SetPriority   *int64      `json:"set_priority,omitempty"`
		ClearPriority bool        `json:"clear_priority,omitempty,omitzero"`
		LinksDelta    *LinksDelta `json:"links_delta,omitempty"`
		// ExpectedContentRevision is the issue's content_revision the caller
		// read before drafting the edit. A stale value answers 412
		// revision_conflict and writes nothing; absent means unconditional.
		ExpectedContentRevision *int64 `json:"expected_content_revision,omitempty" minimum:"0" doc:"Current content_revision of the issue; a title or body edit since then returns 412 revision_conflict and writes nothing."`
	}
}

// LinksDelta describes a batched relationship mutation applied as part of
// PATCH /issues/{ref}. Each entry is a target issue ref (short_id, qualified
// short_id, or ULID — same accepted by the path parameter); direction is
// encoded by the field name from the URL issue's POV.
//
//	add_blocks        — URL issue blocks ref
//	add_blocked_by    — ref blocks URL issue
//	add_related       — URL issue related to ref (canonicalized server-side)
//	set_parent        — set URL issue's parent (replaces existing)
//	remove_parent     — strict: must equal current parent
//	remove_blocks/_blocked_by/_related — idempotent
//
// ExpectedProjectUIDs optionally maps canonical target issue UIDs to the
// immutable project UIDs that must still own them in the edit transaction.
type LinksDelta struct {
	SetParent           *string           `json:"set_parent,omitempty"`
	RemoveParent        *string           `json:"remove_parent,omitempty"`
	AddBlocks           []string          `json:"add_blocks,omitempty"`
	AddBlockedBy        []string          `json:"add_blocked_by,omitempty"`
	AddRelated          []string          `json:"add_related,omitempty"`
	RemoveBlocks        []string          `json:"remove_blocks,omitempty"`
	RemoveBlockedBy     []string          `json:"remove_blocked_by,omitempty"`
	RemoveRelated       []string          `json:"remove_related,omitempty"`
	ExpectedProjectUIDs map[string]string `json:"expected_project_uids,omitempty"`
}

// LinkChanges reports link mutations actually applied. Every entry carries the
// peer's UID and short_id so callers can correlate without a follow-up
// lookup. Empty fields are omitted; entirely empty LinkChanges means every
// link op was a no-op.
type LinkChanges struct {
	ParentSet        *LinkPeer  `json:"parent_set,omitempty"`
	ParentRemoved    *LinkPeer  `json:"parent_removed,omitempty"`
	BlocksAdded      []LinkPeer `json:"blocks_added,omitempty"`
	BlocksRemoved    []LinkPeer `json:"blocks_removed,omitempty"`
	BlockedByAdded   []LinkPeer `json:"blocked_by_added,omitempty"`
	BlockedByRemoved []LinkPeer `json:"blocked_by_removed,omitempty"`
	RelatedAdded     []LinkPeer `json:"related_added,omitempty"`
	RelatedRemoved   []LinkPeer `json:"related_removed,omitempty"`
}

// BlockingCycle describes a loop of open issues through a newly added link.
type BlockingCycle struct {
	Path []IssueRef `json:"path" doc:"The first issue blocks the second via the added link. Each issue blocks the next, and the last blocks the first."`
}

// EditIssueResponse extends MutationResponse with a Changes block describing
// link mutations actually applied. Field-only edits leave Changes empty.
//
// A single PATCH can emit up to three events (issue.updated for non-priority
// field changes, issue.priority_set/_cleared for priority, issue.links_changed
// for links). Events carries the full ordered slice. Event is retained as a
// compatibility alias holding the FINAL event from that slice — older
// clients that only knew one-event-per-mutation continue to work, while
// new clients can walk the full slice to observe every transition (e.g.
// distinguishing a priority change from a link change).
type EditIssueResponse struct {
	ProjectNameHeader
	Body struct {
		Issue          db.Issue        `json:"issue"`
		Event          *db.Event       `json:"event"`
		Events         []db.Event      `json:"events,omitempty"`
		Changed        bool            `json:"changed"`
		Changes        *LinkChanges    `json:"changes,omitzero"`
		BlockingCycles []BlockingCycle `json:"blocking_cycles,omitempty" doc:"Distinct cycles of open issues visible after commit, with at most one path per added blocking link."`
	}
}

// CommentRequest is POST /api/v1/projects/{id}/issues/{ref}/comments.
type CommentRequest struct {
	ProjectTarget
	Ref            string `path:"ref" required:"true"`
	IdempotencyKey string `header:"Idempotency-Key"`
	Body           struct {
		Teammate *string `json:"teammate,omitempty"`
		Actor    string  `json:"actor,omitempty"`
		Body     string  `json:"body" required:"true"`
		ReplyTo  string  `json:"reply_to,omitempty"`
		Kind     string  `json:"kind,omitempty" enum:"reply,confirm,refute,supersede" doc:"reply is a general response; confirm asserts verification or reproduction"`
		Force    bool    `json:"force,omitempty"`
	}
}

// EditCommentRequest is PATCH /api/v1/projects/{id}/issues/{ref}/comments/{comment_ref}.
type EditCommentRequest struct {
	ProjectID  int64  `path:"project_id" required:"true"`
	Ref        string `path:"ref" required:"true"`
	CommentRef string `path:"comment_ref" required:"true"`
	Body       struct {
		Actor string `json:"actor" required:"true"`
		Body  string `json:"body" required:"true"`
	}
}

// CommentResponse mirrors MutationResponse but adds the new comment row.
type CommentResponse struct {
	ProjectNameHeader
	Body struct {
		Issue   db.Issue   `json:"issue"`
		Comment db.Comment `json:"comment"`
		Event   *db.Event  `json:"event"`
		Changed bool       `json:"changed"`
	}
}

// ActionRequest is POST /api/v1/projects/{id}/issues/{ref}/actions/reopen.
// CloseActionRequest adds the close-only retry and revision headers.
// Reason is enforced to the schema's CHECK list so unsupported values surface
// as 400 validation rather than a SQLite constraint failure (500 internal).
// Message, Evidence, and DryRun are close-only inputs (anti-agent-justification);
// reopen ignores them.
type ActionRequest struct {
	ProjectID int64  `path:"project_id" required:"true"`
	Ref       string `path:"ref" required:"true"`
	IfMatch   string `header:"If-Match"`
	Body      ActionRequestBody
}

// CloseActionRequest adds retry and optimistic-concurrency headers to the
// shared issue action body.
type CloseActionRequest struct {
	Surface        string `header:"X-Kata-Surface" doc:"Client interface for action telemetry (web, tui, or cli); other values are ignored."`
	ProjectID      int64  `path:"project_id" required:"true"`
	Ref            string `path:"ref" required:"true"`
	IdempotencyKey string `header:"Idempotency-Key"`
	IfMatch        string `header:"If-Match"`
	Body           CloseActionRequestBody
}

// CloseActionRequestBody extends the legacy action body with a close-only
// protocol marker and optional session provenance. Older daemons reject unknown
// fields before they can ignore retry headers or provenance and mutate an issue.
type CloseActionRequestBody struct {
	ActionRequestBody
	RetryProtocol       string                 `json:"retry_protocol,omitempty" enum:"close-v1,"`
	Transcript          *transcript.Transcript `json:"transcript,omitempty"`
	TranscriptSelection *TranscriptSelection   `json:"transcript_selection,omitempty"`
}

// TranscriptSelection binds a candidate session to the chosen project policy.
type TranscriptSelection struct {
	ProjectID int64 `json:"project_id" minimum:"0"`
	Record    bool  `json:"record" required:"true"`
}

// ActionRequestBody is the shared JSON body for close and reopen actions.
type ActionRequestBody struct {
	Actor   string `json:"actor,omitempty"`
	Reason  string `json:"reason,omitempty" enum:"done,wontfix,duplicate,superseded,audit-no-change,"`
	Message string `json:"message,omitempty"`
	// Source signals the caller's UI surface. "tui" relaxes the
	// substance / evidence validation so an interactive human close
	// is one keystroke, but only over an owner-local Unix socket or
	// direct, unforwarded loopback TCP connection. Forwarded TCP,
	// non-loopback TCP, and identity-backed, trusted-proxy, or browser
	// principals get full validation even when they send source="tui".
	// Structural guards (parent-close, sibling throttle) always apply.
	// Empty string means "agent / CLI" and gets full validation.
	Source   string     `json:"source,omitempty" enum:"tui,"`
	Evidence []Evidence `json:"evidence,omitempty"`
	DryRun   bool       `json:"dry_run,omitempty,omitzero"`
}

// CreateLinkRequest is POST /api/v1/projects/{id}/issues/{ref}/links.
type CreateLinkRequest struct {
	ProjectID int64  `path:"project_id" required:"true"`
	Ref       string `path:"ref" required:"true"`
	IfMatch   string `header:"If-Match"`
	Body      struct {
		Actor   string `json:"actor,omitempty"`
		Type    string `json:"type" required:"true" enum:"parent,blocks,related"`
		ToRef   string `json:"to_ref" required:"true"`
		Replace bool   `json:"replace,omitempty,omitzero"` // type=parent only
	}
}

// LinkPeer identifies one endpoint of a link. Project and QualifiedID are
// always populated (0.2.0): links may span projects, so a bare short_id
// is ambiguous without them. ShortID stays bare — it never carries a
// "project#" prefix. Status carries the peer issue's own status (0.9.0)
// so clients (e.g. `kata list` human output) can render a blocked glyph
// without an extra per-peer lookup.
type LinkPeer struct {
	UID         string `json:"uid"`
	ShortID     string `json:"short_id"`
	Project     string `json:"project"`
	QualifiedID string `json:"qualified_id"`
	Status      string `json:"status"`
}

// LinkOut is the wire projection of a link with both endpoints rendered as
// LinkPeer (UID + short_id) so clients can correlate by either identifier
// without an extra lookup.
type LinkOut struct {
	ID        int64     `json:"id"`
	From      LinkPeer  `json:"from"`
	To        LinkPeer  `json:"to"`
	Type      string    `json:"type"`
	Author    string    `json:"author"`
	CreatedAt time.Time `json:"created_at"`
}

// CreateLinkResponse extends MutationResponse with the new link's wire
// projection (handlers populate `Link` for both new and no-op cases).
type CreateLinkResponse struct {
	Body struct {
		Issue   db.Issue  `json:"issue"`
		Link    LinkOut   `json:"link"`
		Event   *db.Event `json:"event"`
		Changed bool      `json:"changed"`
	}
}

// DeleteLinkRequest is DELETE /api/v1/projects/{id}/issues/{ref}/links/{link_id}.
// Actor is in the query string because DELETE bodies are non-portable.
type DeleteLinkRequest struct {
	ProjectID int64  `path:"project_id" required:"true"`
	Ref       string `path:"ref" required:"true"`
	LinkID    int64  `path:"link_id" required:"true"`
	Actor     string `query:"actor" required:"true"`
	IfMatch   string `header:"If-Match"`
}

// RemoveProjectRequest is DELETE /api/v1/projects/{id} — archives the project
// (#24). Force=true overrides the open-issue refusal.
type RemoveProjectRequest struct {
	ProjectID int64  `path:"project_id" required:"true"`
	Actor     string `query:"actor" required:"true"`
	Force     bool   `query:"force,omitempty"`
}

// RemoveProjectResponse carries the archived project + the project.removed
// event the caller can replay or display.
type RemoveProjectResponse struct {
	Body struct {
		Project ProjectOut `json:"project"`
		Event   *db.Event  `json:"event"`
	}
}

// ProjectPurgeRequest is POST /api/v1/projects/{project_id}/actions/purge.
// Confirm gates the irreversible removal via the X-Kata-Confirm header
// ("PURGE <project_name>"); Reason is an optional audit note.
type ProjectPurgeRequest struct {
	ProjectID int64  `path:"project_id" required:"true"`
	Confirm   string `header:"X-Kata-Confirm"`
	Body      struct {
		Actor  string `json:"actor" required:"true"`
		Reason string `json:"reason,omitempty"`
	}
}

// ProjectPurgeResponse carries the durable project-purge tombstone so the
// caller sees the captured counts and reserved SSE reset cursor without a
// follow-up GET.
type ProjectPurgeResponse struct {
	Body struct {
		ProjectPurgeLog db.ProjectPurgeLog `json:"project_purge_log"`
	}
}

// RestoreProjectRequest is POST /api/v1/projects/{id}/restore. The action is
// idempotent: already-active projects return changed=false with no event.
type RestoreProjectRequest struct {
	ProjectID int64  `path:"project_id" required:"true"`
	Actor     string `query:"actor" required:"true"`
}

// RestoreProjectResponse carries the active project, optional project.restored
// event, and changed=false for retry/no-op restores.
type RestoreProjectResponse struct {
	Body struct {
		Project ProjectOut `json:"project"`
		Event   *db.Event  `json:"event"`
		Changed bool       `json:"changed"`
	}
}

// DetachProjectAliasRequest is DELETE /api/v1/projects/{id}/aliases/{alias_id}.
// Force=true overrides the last-alias refusal.
type DetachProjectAliasRequest struct {
	ProjectID int64  `path:"project_id" required:"true"`
	AliasID   int64  `path:"alias_id" required:"true"`
	Actor     string `query:"actor" required:"true"`
	Force     bool   `query:"force,omitempty"`
}

// DetachProjectAliasResponse carries the dropped alias + the
// project.alias_removed event.
type DetachProjectAliasResponse struct {
	Body struct {
		Alias db.ProjectAlias `json:"alias"`
		Event *db.Event       `json:"event"`
	}
}

// AttachProjectAliasRequest is POST /api/v1/projects/{id}/aliases.
// Reassign=true moves an alias off the project that holds it.
type AttachProjectAliasRequest struct {
	ProjectID int64 `path:"project_id" required:"true"`
	Body      struct {
		AliasInput
		Reassign bool   `json:"reassign,omitempty,omitzero"`
		Actor    string `json:"actor,omitempty"`
	}
}

// AttachProjectAliasResponse carries the project, its alias and the recorded
// events. An alias already on the project returns changed=false and no events.
type AttachProjectAliasResponse struct {
	Body struct {
		Project ProjectOut      `json:"project"`
		Alias   db.ProjectAlias `json:"alias"`
		Changed bool            `json:"changed"`
		Events  []db.Event      `json:"events"`
	}
}

// AddLabelRequest is POST /api/v1/projects/{id}/issues/{ref}/labels.
type AddLabelRequest struct {
	ProjectTarget
	Ref     string `path:"ref" required:"true"`
	IfMatch string `header:"If-Match"`
	Body    struct {
		Actor string `json:"actor,omitempty"`
		Label string `json:"label" required:"true"`
	}
}

// AddLabelResponse extends the standard envelope with the new label row.
type AddLabelResponse struct {
	ProjectNameHeader
	Body struct {
		Issue   db.Issue      `json:"issue"`
		Label   db.IssueLabel `json:"label"`
		Event   *db.Event     `json:"event"`
		Changed bool          `json:"changed"`
	}
}

// UpdateLabelsRequest is PATCH /api/v1/projects/{id}/issues/{ref}/labels.
// Remove is applied before Add, both inside one transaction.
type UpdateLabelsRequest struct {
	ProjectTarget
	Ref     string `path:"ref" required:"true"`
	IfMatch string `header:"If-Match"`
	Body    struct {
		Actor  string   `json:"actor,omitempty"`
		Add    []string `json:"add,omitempty" doc:"Labels to attach. Labels already attached change nothing."`
		Remove []string `json:"remove,omitempty" doc:"Labels to detach. Labels not attached change nothing. A label must not appear in both add and remove."`
	}
}

// UpdateLabelsResponse answers with the issue's labels after the change, read
// in the same transaction, so a caller never has to guess which labels remain.
type UpdateLabelsResponse struct {
	ProjectNameHeader
	Body struct {
		Issue   db.Issue   `json:"issue"`
		Labels  []string   `json:"labels" doc:"The issue's labels after the change, sorted."`
		Events  []db.Event `json:"events" doc:"issue.unlabeled then issue.labeled events the request recorded; empty when nothing changed."`
		Changed bool       `json:"changed"`
	}
}

// RemoveLabelRequest is DELETE /api/v1/projects/{id}/issues/{ref}/labels/{label}.
type RemoveLabelRequest struct {
	ProjectID int64  `path:"project_id" required:"true"`
	Ref       string `path:"ref" required:"true"`
	Label     string `path:"label" required:"true"`
	Actor     string `query:"actor"`
	IfMatch   string `header:"If-Match"`
}

// AssignRequest is POST /api/v1/projects/{id}/issues/{ref}/actions/assign.
type AssignRequest struct {
	ProjectID int64  `path:"project_id" required:"true"`
	Ref       string `path:"ref" required:"true"`
	IfMatch   string `header:"If-Match"`
	Body      struct {
		Actor string `json:"actor,omitempty"`
		Owner string `json:"owner" required:"true"`
	}
}

// PriorityRequest is POST /api/v1/projects/{id}/issues/{ref}/actions/priority.
// Priority is the new value 0..4 (0=highest, 4=lowest); omitting the field or
// passing null clears the issue's priority. The handler emits
// issue.priority_set or issue.priority_cleared depending on the transition,
// or no event when the new value matches the current one.
type PriorityRequest struct {
	ProjectID int64  `path:"project_id" required:"true"`
	Ref       string `path:"ref" required:"true"`
	IfMatch   string `header:"If-Match"`
	Body      struct {
		Actor    string `json:"actor,omitempty"`
		Priority *int64 `json:"priority,omitempty"`
	}
}

// UnassignRequest is POST /api/v1/projects/{id}/issues/{ref}/actions/unassign.
// Same shape as AssignRequest minus owner.
type UnassignRequest struct {
	ProjectID int64  `path:"project_id" required:"true"`
	Ref       string `path:"ref" required:"true"`
	IfMatch   string `header:"If-Match"`
	Body      struct {
		Actor         string  `json:"actor,omitempty"`
		ExpectedOwner *string `json:"expected_owner,omitempty"`
	}
}

// ClaimRequest is POST /api/v1/projects/{id}/issues/{ref}/actions/claim.
type ClaimRequest struct {
	ProjectID     int64  `path:"project_id" required:"true"`
	Ref           string `path:"ref" required:"true"`
	Authorization string `header:"Authorization"`
	Body          ClaimRequestBody
}

// ClaimRequestBody contains the issue-assignment claim options.
type ClaimRequestBody struct {
	Actor      string `json:"actor,omitempty"`
	Force      bool   `json:"force,omitempty,omitzero"`
	IfUnowned  bool   `json:"if_unowned,omitempty,omitzero"`
	TTLSeconds *int64 `json:"ttl_seconds,omitempty" minimum:"60" maximum:"86400"`
}

// ClaimResponse is the response for POST /api/v1/projects/{id}/issues/{ref}/actions/claim.
type ClaimResponse struct {
	Body ClaimResponseBody
}

// ClaimResponseBody returns the resulting issue and committed events in order.
// Event remains the final assignment event for existing clients.
type ClaimResponseBody struct {
	Issue db.Issue  `json:"issue"`
	Event *db.Event `json:"event,omitempty"`
	// Events is a required array, never null: construction sites normalize a
	// nil slice to the empty array at the response boundary.
	Events []db.Event `json:"events"`
	// ReplayEvents carries assignment prerequisites to a federated spoke. The
	// spoke consumes these events before Events and omits them from its response.
	// Responses to claim-only federation enrollments carry assignment lifecycle
	// events only, with the issue projected to identity + assignment fields.
	ReplayEvents  []db.Event `json:"replay_events,omitempty"`
	Changed       bool       `json:"changed"`
	PreviousOwner *string    `json:"previous_owner,omitempty"`
}

// NextClaimAPIVersion is the first daemon API with atomic ready claims.
const NextClaimAPIVersion = "0.157.0"

// ClaimNextReadyIssueRequest selects and assigns one ready issue in the project.
type ClaimNextReadyIssueRequest struct {
	ProjectID      int64  `path:"project_id" required:"true"`
	Authorization  string `header:"Authorization"`
	IdempotencyKey string `header:"Idempotency-Key" maxLength:"256"`
	Body           ClaimNextReadyIssueRequestBody
}

// ClaimNextReadyIssueRequestBody filters the unowned queue before selection.
type ClaimNextReadyIssueRequestBody struct {
	Actor         string   `json:"actor,omitempty"`
	TTLSeconds    int64    `json:"ttl_seconds" minimum:"60" maximum:"86400"`
	Labels        []string `json:"labels,omitempty"`
	ExcludeLabels []string `json:"exclude_labels,omitempty"`
}

// ClaimNextReadyIssueResponse contains the selected issue or an empty result.
type ClaimNextReadyIssueResponse struct {
	Body ClaimNextReadyIssueResponseBody
}

// ClaimNextReadyIssueResponseBody reports the current assignment.
type ClaimNextReadyIssueResponseBody struct {
	Held    bool      `json:"held" doc:"True if the issue was open and its unexpired owner was the caller's actor name when the daemon answered, even if it was released or expired and claimed again under that name. Concurrent runs that need to tell their claims apart should use different actor names. Start work only when it is true. The issue can still be reassigned before the reply arrives."`
	Issue   *IssueOut `json:"issue"`
	Changed bool      `json:"changed"`
}

// TransformSchema preserves the required null value for an empty queue.
func (ClaimNextReadyIssueResponseBody) TransformSchema(registry huma.Registry, schema *huma.Schema) *huma.Schema {
	schema.Properties["issue"] = requiredNullableObjectSchema[IssueOut](registry)
	return schema
}

// ReadyRequest is GET /api/v1/projects/{id}/ready.
type ReadyRequest struct {
	ProjectID     int64    `path:"project_id" required:"true"`
	Sort          string   `query:"sort,omitempty" enum:"priority," doc:"priority = priority ascending, unprioritized last, then updated_at descending and id descending; empty preserves ready order"`
	Limit         int      `query:"limit,omitempty"`
	Unowned       bool     `query:"unowned,omitempty"`
	Owner         string   `query:"owner,omitempty"`
	Labels        []string `query:"label,explode"`
	ExcludeLabels []string `query:"exclude_label,explode"`
}

// ReadyResponse is the ready-issue list. Rows are hydrated IssueOuts so
// human/agent renderers get labels (and the other list-parity fields)
// without a follow-up fetch per row.
type ReadyResponse struct {
	Body struct {
		Issues []IssueOut `json:"issues"`
	}
}

// ReadyGlobalRequest is GET /api/v1/ready (no project_id; spans every
// non-archived project).
type ReadyGlobalRequest struct {
	Sort          string   `query:"sort,omitempty" enum:"priority," doc:"priority = priority ascending, unprioritized last, then updated_at descending and id descending; empty preserves ready order"`
	Limit         int      `query:"limit,omitempty"`
	Unowned       bool     `query:"unowned,omitempty"`
	Owner         string   `query:"owner,omitempty"`
	Labels        []string `query:"label,explode"`
	ExcludeLabels []string `query:"exclude_label,explode"`
}

// ReadyGlobalIssueOut is one cross-project ready row: a hydrated IssueOut
// plus the project's canonical name so clients can render qualified refs
// (<project>#<short_id>) without a separate lookup.
type ReadyGlobalIssueOut struct {
	IssueOut
	ProjectName string `json:"project_name"`
}

// ReadyGlobalResponse is the cross-project ready-issue list.
type ReadyGlobalResponse struct {
	Body struct {
		Issues []ReadyGlobalIssueOut `json:"issues"`
	}
}

// LabelsListRequest is GET /api/v1/projects/{id}/labels (counts).
type LabelsListRequest struct {
	ProjectID int64 `path:"project_id" required:"true"`
}

// LabelsListResponse is the per-label aggregate.
type LabelsListResponse struct {
	Body struct {
		Labels []db.LabelCount `json:"labels"`
	}
}

// DestructiveActionRequest is POST /api/v1/projects/{id}/issues/{ref}/actions/delete
// and .../actions/purge. Confirm is read from the X-Kata-Confirm header per
// spec §4.4 and must equal the exact strings "DELETE <project>#<short_id>" /
// "PURGE <project>#<short_id>".
type DestructiveActionRequest struct {
	ProjectID int64  `path:"project_id" required:"true"`
	Ref       string `path:"ref" required:"true"`
	Confirm   string `header:"X-Kata-Confirm"`
	Body      struct {
		Actor  string `json:"actor" required:"true"`
		Reason string `json:"reason,omitempty" doc:"Why the issue is removed. Delete records it on the issue.soft_deleted event; purge stores it in purge_log.reason."`
	}
}

// RestoreRequest is POST /api/v1/projects/{id}/issues/{ref}/actions/restore.
// No confirmation header — restore is reversible and idempotent.
type RestoreRequest struct {
	ProjectID int64  `path:"project_id" required:"true"`
	Ref       string `path:"ref" required:"true"`
	Body      struct {
		Actor string `json:"actor" required:"true"`
	}
}

// PurgeResponse extends the standard envelope with the purge_log row so callers
// see the captured counts and reserved SSE cursor without a follow-up GET.
type PurgeResponse struct {
	Body struct {
		PurgeLog db.PurgeLog `json:"purge_log"`
	}
}

// DigestRequest is GET /api/v1/digest (cross-project) and
// /api/v1/projects/{project_id}/digest (per-project). Since/Until are
// RFC3339 timestamps. Actor is a repeated query param: ?actor=alice&actor=bob.
type DigestRequest struct {
	Since  string   `query:"since" required:"true"`
	Until  string   `query:"until,omitempty"`
	Actors []string `query:"actor,explode"`
}

// DigestProjectRequest is the per-project variant. Only the path param differs.
type DigestProjectRequest struct {
	ProjectID int64    `path:"project_id" required:"true"`
	Since     string   `query:"since" required:"true"`
	Until     string   `query:"until,omitempty"`
	Actors    []string `query:"actor,explode"`
}

// DigestTotals is the per-actor and grand-total breakdown of mutations the
// digest understands. Categories that do not apply to a window are zero, not
// omitted, so renderers can rely on the field set.
type DigestTotals struct {
	Created         int `json:"created"`
	Closed          int `json:"closed"`
	Reopened        int `json:"reopened"`
	Commented       int `json:"commented"`
	Edited          int `json:"edited"`
	Assigned        int `json:"assigned"`
	Unassigned      int `json:"unassigned"`
	PrioritySet     int `json:"priority_set"`
	PriorityCleared int `json:"priority_cleared"`
	Labeled         int `json:"labeled"`
	Unlabeled       int `json:"unlabeled"`
	Linked          int `json:"linked"`
	Unlinked        int `json:"unlinked"`
	Unblocked       int `json:"unblocked"`
	Deleted         int `json:"deleted"`
	Restored        int `json:"restored"`
	Other           int `json:"other"`
}

// DigestIssueActions is the per-issue summary inside one actor's section.
// IssueShortID/IssueUID identify the issue (UID is canonical; short_id is a
// display snapshot). Actions is a stable, ordered list of human-readable
// action tokens (e.g. "created", "commented:2", "closed:done", "labeled:bug",
// "unblocks kata#abc4"). The aggregator collapses repeated comments into a
// count and joins the close reason / label name into the token so the
// renderer can stay dumb.
type DigestIssueActions struct {
	ProjectID    int64    `json:"project_id"`
	ProjectName  string   `json:"project_name"`
	IssueUID     string   `json:"issue_uid"`
	IssueShortID string   `json:"issue_short_id"`
	Actions      []string `json:"actions"`
}

// DigestActorEntry is one actor's slice of the digest. Issues is sorted by
// issue UID for stable rendering.
type DigestActorEntry struct {
	Actor  string               `json:"actor"`
	Totals DigestTotals         `json:"totals"`
	Issues []DigestIssueActions `json:"issues"`
}

// DigestResponse is the digest payload. ProjectID is 0 for cross-project
// requests, otherwise the requested project. Actors is sorted by actor name.
type DigestResponse struct {
	Body struct {
		Since      time.Time          `json:"since"`
		Until      time.Time          `json:"until"`
		ProjectID  int64              `json:"project_id"`
		EventCount int                `json:"event_count"`
		Totals     DigestTotals       `json:"totals"`
		Actors     []DigestActorEntry `json:"actors"`
	}
}

// SearchRequest is GET /api/v1/projects/{id}/search?q=...&limit=...&include_deleted=...&mode=...
//
// Mode selects the search strategy. "auto" (or empty) resolves to hybrid when
// embeddings are configured, else lexical. "lexical" forces FTS-only.
// "hybrid"/"semantic" require [search.embeddings]: an unconfigured daemon
// returns 400, and a vector-leg failure returns 503 rather than silently
// degrading.
type SearchRequest struct {
	Cursor string `query:"cursor,omitempty" doc:"Continuation for explicit lexical search with sort=oldest"`
	Sort   string `query:"sort,omitempty" enum:"oldest," doc:"oldest selects exhaustive creation-ordered lexical pages; omit for relevance ranking"`

	Status         string   `query:"status,omitempty" enum:"open,closed" doc:"Issue status; omit to search open and closed issues"`
	ProjectID      int64    `path:"project_id" required:"true"`
	Query          string   `query:"q" required:"true"`
	Limit          int      `query:"limit,omitempty"`
	IncludeDeleted bool     `query:"include_deleted,omitempty"`
	Mode           string   `query:"mode,omitempty" enum:"auto,lexical,hybrid,semantic"`
	Labels         []string `query:"label,explode"`
	ExcludeLabels  []string `query:"exclude_label,explode"`
}

// SearchHit is one row in SearchResponse. Score is mode-scoped — negated raw
// backend-native lexical relevance (higher = better match), the RRF fusion score (hybrid), or
// cosine similarity (semantic). MatchedIn lists the contributing sources: FTS
// column names for the lexical leg plus "semantic" when the vector leg matched.
// A lexical hit that needs a close message ranks last with score 0 and lists
// "close_message" in matched_in.
type SearchHit struct {
	WebURL         string         `json:"web_url,omitempty" doc:"Browser URL for this issue in the owning daemon."`
	Issue          db.Issue       `json:"issue"`
	Successor      *IssueRef      `json:"successor,omitempty" doc:"For an issue closed as duplicate or superseded: the issue its close names, when the caller may see it."`
	Blocked        bool           `json:"blocked,omitempty,omitzero" doc:"Whether this issue is actively blocked per the ready predicate."`
	Score          float64        `json:"score"`
	MatchedIn      []string       `json:"matched_in"`
	MatchedComment *SearchComment `json:"matched_comment,omitempty" doc:"One matching comment for a local hit found only in comments."`
}

// SearchComment identifies one comment that contributed to a lexical hit.
type SearchComment struct {
	Handle  string `json:"handle" doc:"Comment handle as shown by kata show (c: followed by a unique suffix)."`
	Excerpt string `json:"excerpt" doc:"Plain text around a matched term, limited to 160 characters."`
}

// SearchResponse mirrors spec §4.10. Mode is the effective mode actually run
// (always present). Degraded is true either when an auto request fell back to
// lexical because the vector leg could not run, or when an auto-resolved
// hybrid search exhausted the label-filtered vector candidate ceiling and may
// be incomplete. Explicit hybrid/semantic requests return 503 for either
// condition instead. DegradedReason carries the underlying cause. Both
// degraded fields are omitted on the baseline path so an unconfigured daemon's
// response is byte-identical to its pre-semantic shape apart from the
// always-present mode echo.
type SearchResponse struct {
	EmbeddingsConfigured string `header:"X-Kata-Embeddings-Configured" doc:"Whether the daemon has an embeddings provider configured."`
	Body                 struct {
		PageMetadata

		Query          string      `json:"query"`
		Mode           string      `json:"mode"`
		Degraded       bool        `json:"degraded,omitzero"`
		DegradedReason string      `json:"degraded_reason,omitzero"`
		Results        []SearchHit `json:"results"`
	}
}

// SearchAllRequest selects one creation-ordered page across active projects.
type SearchAllRequest struct {
	Query          string   `query:"q" required:"true"`
	Mode           string   `query:"mode" required:"true" enum:"lexical"`
	ProjectIDs     []int64  `query:"project_ids,explode" doc:"Restrict to these positive project IDs"`
	Cursor         string   `query:"cursor,omitempty"`
	Limit          int      `query:"limit,omitempty" doc:"Maximum results per page, default 20"`
	Status         string   `query:"status,omitempty" enum:"open,closed"`
	IncludeDeleted bool     `query:"include_deleted,omitempty"`
	Labels         []string `query:"label,explode"`
	ExcludeLabels  []string `query:"exclude_label,explode"`
}

// GlobalSearchHit includes the project identity for a search result.
type GlobalSearchHit struct {
	SearchHit
	ProjectName string `json:"project_name"`
	QualifiedID string `json:"qualified_id"`
}

// SearchAllResponse contains a page of global search results.
type SearchAllResponse struct {
	Body struct {
		PageMetadata
		Query   string            `json:"query"`
		Mode    string            `json:"mode"`
		Results []GlobalSearchHit `json:"results"`
	}
}

// ImportRequest is POST /api/v1/projects/{project_id}/imports. It carries a
// normalized external issue batch that the daemon passes to db.ImportBatch.
type ImportRequest struct {
	ProjectID int64 `path:"project_id" required:"true"`
	Body      struct {
		Actor  string             `json:"actor" required:"true"`
		Source string             `json:"source" required:"true"`
		Items  []ImportIssueInput `json:"items"`
	}
}

// ImportIssueInput is one normalized issue in an import request.
type ImportIssueInput struct {
	ExternalID   string               `json:"external_id" required:"true"`
	Title        string               `json:"title" required:"true"`
	Body         string               `json:"body,omitempty"`
	Author       string               `json:"author" required:"true"`
	Owner        *string              `json:"owner,omitempty"`
	Priority     *int64               `json:"priority,omitempty"`
	Status       string               `json:"status" enum:"open,closed"`
	ClosedReason *string              `json:"closed_reason,omitempty" enum:"done,wontfix,duplicate,superseded,audit-no-change,"`
	CreatedAt    time.Time            `json:"created_at" required:"true"`
	UpdatedAt    time.Time            `json:"updated_at" required:"true"`
	ClosedAt     *time.Time           `json:"closed_at,omitempty"`
	Labels       []string             `json:"labels,omitempty"`
	Comments     []ImportCommentInput `json:"comments,omitempty"`
	Links        []ImportLinkInput    `json:"links,omitempty"`
}

// ImportCommentInput is one normalized external comment.
type ImportCommentInput struct {
	ExternalID string    `json:"external_id" required:"true"`
	Author     string    `json:"author" required:"true"`
	Body       string    `json:"body" required:"true"`
	CreatedAt  time.Time `json:"created_at" required:"true"`
}

// ImportLinkInput is one normalized external relationship. TargetExternalID
// resolves against issues from the same source and project.
type ImportLinkInput struct {
	Type             string `json:"type" required:"true" enum:"parent,blocks,related"`
	TargetExternalID string `json:"target_external_id" required:"true"`
}

// ImportResponse returns db.ImportBatchResult at the response body top level.
type ImportResponse struct {
	Body db.ImportBatchResult
}

// AuditClosesFiltersAPIVersion is the first daemon API that filters closes by issue and session.
const AuditClosesFiltersAPIVersion = "0.158.0"

// AuditClosesRequest is GET /api/v1/audit/closes. The window defaults to
// (zero, now). Filters compose via AND; all are optional. NoEvidence
// narrows to closes whose `Flags` includes "no-evidence".
type AuditClosesRequest struct {
	ProjectID  int64  `query:"project_id" required:"true"`
	Since      string `query:"since,omitempty" doc:"RFC3339 timestamp (default: zero time)"`
	Until      string `query:"until,omitempty" doc:"RFC3339 timestamp (default: now)"`
	Actor      string `query:"actor,omitempty" doc:"Filter by the actor who closed the issue"`
	Issue      string `query:"issue,omitempty" doc:"Issue reference in the audited project"`
	Session    string `query:"session,omitempty" doc:"Exact session_id recorded on the close"`
	Parent     string `query:"parent,omitempty" doc:"filter to closes of children of parent <ref>"`
	Reason     string `query:"reason,omitempty"`
	NoEvidence bool   `query:"no_evidence,omitempty"`
}

// AuditCloseRow is one row in AuditClosesResponse. Flags includes
// computed markers — "no-evidence" when an evidence-required close
// carried no items, "throttled" when this actor previously tripped a
// throttle on this issue (sibling-burst or duplicate-message) before
// the close eventually succeeded. EvidenceTypes lists the typed
// evidence items from the close event payload (e.g. "commit", "pr").
// Message is the close message verbatim. EventID is the close event's
// immutable ID; rows are ordered by it, so it serves as a stable
// pagination cursor. ParentUID is the close-time frozen parent UID when
// the event recorded one, giving Parent's display ref immutable
// provenance.
type AuditCloseRow struct {
	Time          string                 `json:"time"`
	Actor         string                 `json:"actor"`
	Issue         string                 `json:"issue"`
	Parent        string                 `json:"parent,omitempty"`
	ParentUID     string                 `json:"parent_uid,omitempty"`
	Reason        string                 `json:"reason"`
	EvidenceTypes []string               `json:"evidence_types,omitempty"`
	Flags         []string               `json:"flags,omitempty"`
	Message       string                 `json:"message,omitempty"`
	Transcript    *transcript.Transcript `json:"transcript,omitempty"`
	EventID       int64                  `json:"event_id"`
}

// AuditClosesResponse wraps the AuditCloseRow list. Rows is never nil
// in JSON output (handler emits an empty slice when no rows match).
type AuditClosesResponse struct {
	Body struct {
		Rows []AuditCloseRow `json:"rows"`
	}
}

// RecurrenceTemplateInput is the JSON wire shape for the template fields
// embedded in a CreateRecurrenceRequest. Mirrors db.RecurrenceTemplate but
// stays in the api package so the public surface doesn't leak db-package
// types into request bodies. Labels are accepted as a JSON array of strings;
// metadata is an opaque JSON object.
type RecurrenceTemplateInput struct {
	Title    string        `json:"title" required:"true"`
	Body     string        `json:"body,omitempty"`
	Owner    *string       `json:"owner,omitempty"`
	Priority *int64        `json:"priority,omitempty"`
	Labels   []string      `json:"labels,omitempty"`
	Metadata JSONRawObject `json:"metadata,omitempty"`
}

// CreateRecurrenceRequest is POST /api/v1/projects/{project_id}/recurrences.
//
// An optional If-Match carries the "rev-N" ETag of the initial issue and is
// accepted only with initial_issue_ref; a revision other than N is 412.
type CreateRecurrenceRequest struct {
	ProjectID int64  `path:"project_id" required:"true"`
	IfMatch   string `header:"If-Match"`
	Body      struct {
		Actor           string                  `json:"actor,omitempty"`
		InitialIssueRef string                  `json:"initial_issue_ref,omitempty"`
		RRule           string                  `json:"rrule" required:"true"`
		DTStart         string                  `json:"dtstart" required:"true"`
		Timezone        string                  `json:"timezone" required:"true" doc:"IANA time zone such as America/New_York or UTC. Local is rejected because it depends on the daemon host."`
		Template        RecurrenceTemplateInput `json:"template"`
	}
}

// CreateRecurrenceResponse returns the new recurrence row.
type CreateRecurrenceResponse struct {
	Body struct {
		Recurrence db.Recurrence `json:"recurrence"`
	}
}

// ListRecurrencesRequest is GET /api/v1/projects/{project_id}/recurrences.
type ListRecurrencesRequest struct {
	ProjectID int64 `path:"project_id" required:"true"`
}

// ListRecurrencesResponse wraps the recurrence list.
type ListRecurrencesResponse struct {
	Body struct {
		Recurrences []db.Recurrence `json:"recurrences"`
	}
}

// ShowRecurrenceRequest is GET /api/v1/projects/{project_id}/recurrences/{recurrence_uid}.
type ShowRecurrenceRequest struct {
	ProjectID     int64  `path:"project_id" required:"true"`
	RecurrenceUID string `path:"recurrence_uid" required:"true"`
}

// ShowRecurrenceResponse returns a single recurrence row.
type ShowRecurrenceResponse struct {
	Body struct {
		Recurrence db.Recurrence `json:"recurrence"`
	}
}

// RecurrenceTemplateUpdateInput carries the partial-update shape for the
// recurrence template. Pointer fields use nil for "no change"; nullable scalar
// fields have explicit clear operations because JSON null also decodes to nil.
type RecurrenceTemplateUpdateInput struct {
	Title         *string                `json:"title,omitempty"`
	Body          *string                `json:"body,omitempty"`
	Owner         *string                `json:"owner,omitempty"`
	ClearOwner    bool                   `json:"clear_owner,omitempty,omitzero"`
	Priority      *int64                 `json:"priority,omitempty"`
	ClearPriority bool                   `json:"clear_priority,omitempty,omitzero"`
	Labels        *[]string              `json:"labels,omitempty"`
	Metadata      *JSONNullableRawObject `json:"metadata,omitempty" nullable:"true"`
}

// PatchRecurrenceRequest is PATCH /api/v1/projects/{project_id}/recurrences/{recurrence_uid}.
// If-Match is required and carries the current "rev-N" ETag for optimistic concurrency.
type PatchRecurrenceRequest struct {
	ProjectID     int64  `path:"project_id" required:"true"`
	RecurrenceUID string `path:"recurrence_uid" required:"true"`
	IfMatch       string `header:"If-Match"`
	Body          struct {
		Actor    string                         `json:"actor,omitempty"`
		RRule    *string                        `json:"rrule,omitempty"`
		DTStart  *string                        `json:"dtstart,omitempty"`
		Timezone *string                        `json:"timezone,omitempty" doc:"IANA time zone such as America/New_York or UTC. Changes to Local are rejected; an existing Local value may be retained by omitting timezone or echoing Local."`
		Template *RecurrenceTemplateUpdateInput `json:"template,omitempty"`
	}
}

// PatchRecurrenceResponse returns the patched recurrence and the new ETag.
type PatchRecurrenceResponse struct {
	ETag string `header:"ETag"`
	Body struct {
		Recurrence db.Recurrence `json:"recurrence"`
		Changed    bool          `json:"changed"`
	}
}

// DeleteRecurrenceRequest is DELETE /api/v1/projects/{project_id}/recurrences/{recurrence_uid}.
// If-Match is required and carries the current "rev-N" ETag for optimistic concurrency.
type DeleteRecurrenceRequest struct {
	ProjectID     int64  `path:"project_id" required:"true"`
	RecurrenceUID string `path:"recurrence_uid" required:"true"`
	IfMatch       string `header:"If-Match" required:"true"`
	Actor         string `query:"actor"`
}

// DeleteRecurrenceResponse is the 204 No Content envelope for soft-delete.
// The 204 status is set via DefaultStatus in the huma.Operation; no body is returned.
type DeleteRecurrenceResponse struct{}

// MetadataPatchGuard conditionally applies an issue metadata patch based on
// the current value of the patched key. Exactly one of IfValue or IfAbsent is
// required when a guard is present.
type MetadataPatchGuard struct {
	Key      string  `json:"key"`
	IfValue  *string `json:"if_value,omitempty" doc:"Expected metadata value encoded as JSON text"`
	IfAbsent *bool   `json:"if_absent,omitempty"`
}

// IssueMetadataOut is the narrow local issue shape returned by the metadata
// read endpoint. It deliberately excludes fields whose hydration may require
// relationship or federation work.
type IssueMetadataOut struct {
	ShortID  string        `json:"short_id"`
	Metadata JSONRawObject `json:"metadata"`
	Revision int64         `json:"revision"`
}

// GetIssueMetadataRequest is GET /api/v1/projects/{project_id}/issues/{ref}/metadata.
type GetIssueMetadataRequest struct {
	ProjectID int64  `path:"project_id" required:"true"`
	Ref       string `path:"ref" required:"true"`
}

// GetIssueMetadataResponse returns issue metadata from the local projection.
type GetIssueMetadataResponse struct {
	Body struct {
		Issue IssueMetadataOut `json:"issue"`
	}
}

// PatchIssueMetadataRequest is POST /api/v1/projects/{project_id}/issues/{ref}/metadata.
// If-Match is optional: absent means an unconditional last-write-wins patch;
// present it must be the current `"rev-N"` ETag (412 on mismatch).
type PatchIssueMetadataRequest struct {
	ProjectID int64  `path:"project_id" required:"true"`
	Ref       string `path:"ref" required:"true"`
	IfMatch   string `header:"If-Match"`
	Body      struct {
		Actor string              `json:"actor,omitempty"`
		Patch JSONRawMap          `json:"patch"`
		Guard *MetadataPatchGuard `json:"guard,omitempty"`
	}
}

// PatchIssueMetadataResponse is the response for POST .../issues/{ref}/metadata.
type PatchIssueMetadataResponse struct {
	ETag string `header:"ETag"`
	Body struct {
		Issue   db.Issue  `json:"issue"`
		Event   *db.Event `json:"event,omitempty"`
		Changed bool      `json:"changed"`
	}
}

// PatchProjectMetadataRequest is POST /api/v1/projects/{project_id}/metadata.
// If-Match is optional, with the same semantics as PatchIssueMetadataRequest.
type PatchProjectMetadataRequest struct {
	ProjectID int64  `path:"project_id" required:"true"`
	IfMatch   string `header:"If-Match"`
	Body      struct {
		Actor string     `json:"actor" required:"true"`
		Patch JSONRawMap `json:"patch"`
	}
}

// PatchProjectMetadataResponse is the response for POST .../projects/{project_id}/metadata.
type PatchProjectMetadataResponse struct {
	ETag string `header:"ETag"`
	Body struct {
		Project db.Project `json:"project"`
		Event   *db.Event  `json:"event,omitempty"`
		Changed bool       `json:"changed"`
	}
}

// MoveIssueRequest is POST /api/v1/projects/{project_id}/issues/{ref}/actions/move.
// project_id names the source project; the target project is identified by
// its stable UID in the body. The If-Match header carries the issue's
// expected revision in the standard `"rev-N"` form. A dry-run may omit it;
// the daemon then validates the revision from its source lookup.
type MoveIssueRequest struct {
	ProjectID int64  `path:"project_id" required:"true"`
	Ref       string `path:"ref" required:"true"`
	IfMatch   string `header:"If-Match"`
	Body      struct {
		Actor        string `json:"actor,omitempty"`
		DryRun       bool   `json:"dry_run,omitempty" doc:"Validate without moving; If-Match may be omitted for a preview."`
		Single       bool   `json:"single,omitempty" doc:"Move only this issue instead of its subtree."`
		ToProjectUID string `json:"to_project_uid" required:"true"`
	}
}

// MoveIssueResponse is the response for the move action. ETag carries the
// current revision for a dry-run or the new revision for a move in the
// standard `"rev-N"` form. NewShortID is present when a move allocates the
// issue's target short_id (which may differ from the previous value when the
// projects collide on numbering). A dry-run leaves NewShortID absent.
type MoveIssueResponse struct {
	ETag string `header:"ETag"`
	Body struct {
		Issue      db.Issue   `json:"issue"`
		Issues     []db.Issue `json:"issues,omitempty"`
		EventID    int64      `json:"event_id"`
		NewShortID *string    `json:"new_short_id,omitempty"`
		Changed    bool       `json:"changed"`
	}
}

// Common server-reserved issue metadata keys (see internal/metadata.IssueRegistry).
const (
	MetadataKeyScheduledOn = "scheduled_on"
	MetadataKeyDeadlineOn  = "deadline_on"
	MetadataKeySomeday     = "someday"
	MetadataKeyChecklist   = "checklist"
	MetadataKeyTimezone    = "timezone"
)

// Server-reserved project metadata keys (mirrors internal/metadata.ProjectRegistry).
// Keys outside this set are accepted opaquely by the daemon.
const (
	ProjectMetadataKeyArea = "area"
)

// LocalEmbeddingsStatus reports daemon-wide search setup and its current work.
type LocalEmbeddingsStatus struct {
	Provider          string                   `json:"provider" enum:"none,ollama,built_in,other"`
	Endpoint          string                   `json:"endpoint,omitempty"`
	Model             string                   `json:"model,omitempty"`
	Dimensions        int                      `json:"dimensions,omitempty"`
	DownloadBytes     int64                    `json:"download_bytes"`
	OllamaAvailable   bool                     `json:"ollama_available"`
	CanChange         bool                     `json:"can_change"`
	CanTurnOff        bool                     `json:"can_turn_off,omitempty"`
	CanRestart        bool                     `json:"can_restart,omitempty"`
	RestartInProgress bool                     `json:"restart_in_progress,omitempty"`
	Job               *LocalEmbeddingsJob      `json:"job,omitempty"`
	Indexing          *LocalEmbeddingsIndexing `json:"indexing,omitempty"`
}

// LocalEmbeddingsJob reports the current installation or restart.
type LocalEmbeddingsJob struct {
	State      string `json:"state"`
	Downloaded int64  `json:"downloaded"`
	Total      int64  `json:"total"`
	Error      string `json:"error,omitempty"`
	// TurningOff marks a restart that applies a saved Turn off.
	TurningOff bool `json:"turning_off,omitempty"`
}

// LocalEmbeddingsIndexing reports indexing progress.
type LocalEmbeddingsIndexing struct {
	Cause      string `json:"cause,omitempty"`
	Done       int64  `json:"done"`
	Total      int64  `json:"total"`
	ETASeconds *int64 `json:"eta_seconds,omitempty"`
	Failed     bool   `json:"failed"`
}

// LocalEmbeddingsResponse carries the daemon-wide setup status.
type LocalEmbeddingsResponse struct{ Body LocalEmbeddingsStatus }

// DaemonSettings reports the effective daemon defaults, backup schedule, and
// Docbank connection.
type DaemonSettings struct {
	Timezone     string                `json:"timezone"`
	Backup       DaemonBackupSettings  `json:"backup"`
	BackupLocked bool                  `json:"backup_locked"`
	Docbank      DaemonDocbankSettings `json:"docbank"`
}

// DaemonDocbankSettings reports whether the daemon stores attachments in a
// Docbank and whether it can connect the one on its machine.
type DaemonDocbankSettings struct {
	Connected  bool   `json:"connected"`
	Vault      string `json:"vault,omitempty" doc:"Vault of the Docbank found on the daemon's machine; absent when connected or none is found."`
	CanConnect bool   `json:"can_connect" doc:"Whether the daemon can restart itself to connect a Docbank."`
	Connecting bool   `json:"connecting"`
	Error      string `json:"error,omitempty" doc:"Why the last connection attempt failed."`
}

// DaemonBackupSettings reports the effective backup schedule.
type DaemonBackupSettings struct {
	Dir      string `json:"dir"`
	Interval string `json:"interval"`
	Retain   string `json:"retain"`
	Error    string `json:"error,omitempty"`
}

// DaemonSettingsInput carries the settings to save and apply.
type DaemonSettingsInput struct {
	Timezone       *string            `json:"timezone,omitempty"`
	Backup         *DaemonBackupInput `json:"backup,omitempty"`
	ConnectDocbank bool               `json:"connect_docbank,omitempty" doc:"Connect the Docbank on the daemon's machine, as kata docbank setup --yes does, and restart the daemon."`
	// RequireTokenIdentity switches to per-person tokens and restarts the
	// daemon. It can't be combined with other settings.
	RequireTokenIdentity bool `json:"require_token_identity,omitempty"`
}

// DaemonBackupInput carries the backup schedule to save.
type DaemonBackupInput struct {
	Dir      string `json:"dir"`
	Interval string `json:"interval"`
	Keep     *int   `json:"keep,omitempty"`
}
