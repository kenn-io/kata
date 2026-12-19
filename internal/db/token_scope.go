package db

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/kata/internal/uid"
)

// APITokenScopeKind identifies an immutable native token grant.
type APITokenScopeKind string

const (
	// APITokenScopeIssueSubtree permits ordinary work on one issue subtree.
	APITokenScopeIssueSubtree APITokenScopeKind = "issue_subtree"
)

// APITokenAccess is the immutable access level of one identity token.
type APITokenAccess string

const (
	// APITokenAccessWrite permits every operation the token's actor may perform.
	APITokenAccessWrite APITokenAccess = "write"
	// APITokenAccessRead permits reads; the daemon refuses every change to
	// issues, projects, tokens and settings.
	APITokenAccessRead APITokenAccess = "read"
)

// NormalizeAPITokenAccess maps "" to write and rejects unknown values.
func NormalizeAPITokenAccess(a APITokenAccess) (APITokenAccess, error) {
	switch a {
	case "", APITokenAccessWrite:
		return APITokenAccessWrite, nil
	case APITokenAccessRead:
		return APITokenAccessRead, nil
	default:
		return "", fmt.Errorf("unknown token access %q", a)
	}
}

// restrictedAPITokenDigestPrefix is the v1 restricted-token format generation
// label. It separates restricted tokens (currently read-only) from the plain
// sha256 that releases before schema 63 look up, so older daemons fail closed
// and future token restrictions can share the same two-branch lookup.
const restrictedAPITokenDigestPrefix = "kata:api-token:restricted:v1\x00" //nolint:gosec // Domain-separation label for the stored digest, not a credential.

// APITokenDigest returns the value stored in api_tokens.token_hash. Unrestricted
// write tokens keep the plain hex sha256 of the plaintext; restricted tokens
// (currently read-only) store a domain-separated v1 digest, so a daemon from
// before schema 63, which looks tokens up by the plain digest, cannot find them
// and fails closed. The digest depends on access, so a token's access cannot
// change after creation: that would need the plaintext to store the other digest.
func APITokenDigest(plaintext string, access APITokenAccess) string {
	if access == APITokenAccessRead {
		sum := sha256.Sum256([]byte(restrictedAPITokenDigestPrefix + plaintext))
		return hex.EncodeToString(sum[:])
	}
	sum := sha256.Sum256([]byte(plaintext))
	return hex.EncodeToString(sum[:])
}

// APITokenLookupDigests returns the plain digest for unrestricted write tokens
// and the v1 restricted-format digest for restricted (currently read-only)
// tokens. A lookup accepts a row only when the matched digest matches the row's
// stored access level.
func APITokenLookupDigests(plaintext string) (write, restricted string) {
	return APITokenDigest(plaintext, APITokenAccessWrite), APITokenDigest(plaintext, APITokenAccessRead)
}

// APITokenScope is the redacted, stable identity of one native token grant.
type APITokenScope struct {
	Kind         APITokenScopeKind `json:"kind"`
	ProjectUID   string            `json:"project_uid"`
	RootIssueUID string            `json:"root_issue_uid"`
}

// ValidateAPITokenGrant validates optional expiry on an unscoped token or the complete,
// finite issue-subtree form. Domain existence and project role are checked by
// the daemon when it mints and uses a scoped token.
func ValidateAPITokenGrant(scope *APITokenScope, expiresAt *time.Time) error {
	if scope == nil {
		if expiresAt != nil && expiresAt.IsZero() {
			return errors.New("token expiration must be a finite timestamp")
		}
		return nil
	}
	if expiresAt == nil || expiresAt.IsZero() {
		return errors.New("scoped token requires a finite expiration")
	}
	if scope.Kind != APITokenScopeIssueSubtree {
		return fmt.Errorf("unknown token scope kind %q", scope.Kind)
	}
	if !uid.Valid(scope.ProjectUID) {
		return errors.New("scoped token project_uid must be a valid ULID")
	}
	if !uid.Valid(scope.RootIssueUID) {
		return errors.New("scoped token root_issue_uid must be a valid ULID")
	}
	return nil
}

// ActiveAPITokenGrantMatches reports whether current is still the exact live
// credential admitted at request authentication time. Unscoped tokens may have
// no expiry; scoped grants require matching, unexpired expiry values.
func ActiveAPITokenGrantMatches(current, admitted APIToken, now time.Time) bool {
	if current.ID == 0 || current.ID != admitted.ID || current.Actor != admitted.Actor ||
		current.RevokedAt != nil {
		return false
	}
	if current.Scope == nil || admitted.Scope == nil {
		if current.Scope != nil || admitted.Scope != nil {
			return false
		}
	} else if *current.Scope != *admitted.Scope {
		return false
	}
	if current.ExpiresAt == nil || admitted.ExpiresAt == nil {
		return current.Scope == nil && admitted.Scope == nil &&
			current.ExpiresAt == nil && admitted.ExpiresAt == nil
	}
	return current.ExpiresAt.Equal(*admitted.ExpiresAt) && now.UTC().Before(current.ExpiresAt.UTC())
}
