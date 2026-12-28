package db

import "time"

// ImportKindMCPEventSubscription is the JSONL kind of a stored MCP Events
// subscription. Only full backups and cutover carry it.
const ImportKindMCPEventSubscription = "mcp_event_subscription"

// MCPEventSubscriptionExport is the portable full-backup form of one row of
// mcp_event_subscriptions. It carries every column, including sealed secrets,
// pending bodies and the incarnation, so a restored row resumes where the
// original stopped. Callback URLs and secrets are sensitive; never log it.
type MCPEventSubscriptionExport struct {
	ID                  string     `json:"id"`
	PrincipalAuthority  string     `json:"principal_authority"`
	PrincipalSubject    string     `json:"principal_subject"`
	PrincipalKey        string     `json:"principal_key"`
	Actor               string     `json:"actor"`
	EventName           string     `json:"event_name"`
	Arguments           string     `json:"arguments"`
	CallbackURL         string     `json:"callback_url"`
	SecretEnc           []byte     `json:"secret_enc"`
	PreviousSecretEnc   []byte     `json:"previous_secret_enc,omitzero"`
	PreviousSecretUntil *time.Time `json:"previous_secret_until,omitzero"`
	VerifiedAt          *time.Time `json:"verified_at,omitzero"`
	Incarnation         string     `json:"incarnation"`
	Generation          int64      `json:"generation"`
	State               string     `json:"state"`
	EndReason           string     `json:"end_reason"`
	ExpiresAt           *time.Time `json:"expires_at,omitzero"`
	Dirty               bool       `json:"dirty"`
	CatalogVersion      string     `json:"catalog_version,omitzero"`
	PendingKind         string     `json:"pending_kind,omitzero"`
	PendingMessageID    string     `json:"pending_message_id,omitzero"`
	PendingBody         []byte     `json:"pending_body,omitzero"`
	AttemptCount        int        `json:"attempt_count"`
	NextAttemptAt       *time.Time `json:"next_attempt_at,omitzero"`
	ClaimToken          string     `json:"claim_token,omitzero"`
	ClaimUntil          *time.Time `json:"claim_until,omitzero"`
	FailedSince         *time.Time `json:"failed_since,omitzero"`
	FailedAttempts      int        `json:"failed_attempts"`
	LastDeliveryAt      *time.Time `json:"last_delivery_at,omitzero"`
	LastError           string     `json:"last_error"`
	DeadLetterCount     int        `json:"dead_letter_count"`
	EndedAt             *time.Time `json:"ended_at,omitzero"`
	CreatedAt           time.Time  `json:"created_at"`
	UpdatedAt           time.Time  `json:"updated_at"`
}

// ImportKind identifies a stored MCP Events subscription record.
func (*MCPEventSubscriptionExport) ImportKind() string { return ImportKindMCPEventSubscription }

// Subscription converts the export form back to a stored row.
func (e MCPEventSubscriptionExport) Subscription() MCPEventSubscription {
	return MCPEventSubscription{
		ID: e.ID, PrincipalAuthority: e.PrincipalAuthority, PrincipalSubject: e.PrincipalSubject, PrincipalKey: e.PrincipalKey,
		Actor: e.Actor, EventName: e.EventName, Arguments: []byte(e.Arguments), CallbackURL: e.CallbackURL,
		SecretEnc: e.SecretEnc, PreviousSecretEnc: e.PreviousSecretEnc, PreviousSecretUntil: e.PreviousSecretUntil,
		VerifiedAt: e.VerifiedAt, Incarnation: e.Incarnation, Generation: e.Generation,
		State: MCPEventState(e.State), EndReason: e.EndReason, ExpiresAt: e.ExpiresAt,
		Dirty: e.Dirty, CatalogVersion: e.CatalogVersion, PendingKind: MCPEventPendingKind(e.PendingKind), PendingMessageID: e.PendingMessageID,
		PendingBody: e.PendingBody, AttemptCount: e.AttemptCount,
		NextAttemptAt: e.NextAttemptAt, ClaimToken: e.ClaimToken, ClaimUntil: e.ClaimUntil, FailedSince: e.FailedSince,
		FailedAttempts: e.FailedAttempts, LastDeliveryAt: e.LastDeliveryAt, LastError: e.LastError,
		DeadLetterCount: e.DeadLetterCount, EndedAt: e.EndedAt, CreatedAt: e.CreatedAt, UpdatedAt: e.UpdatedAt,
	}
}
