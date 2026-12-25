package feddb

import (
	"context"
	"crypto/ed25519"
	"errors"

	"go.kenn.io/kata/internal/db"
)

// SignRootResetManifest signs the manifest with its pinned root authority.
func SignRootResetManifest(manifest db.RootResetManifest, snapshot db.RootResetSnapshot, private ed25519.PrivateKey) (db.RootResetManifest, error) {
	if len(private) != ed25519.PrivateKeySize || manifest.KeyID != db.RootPublicKeyID(private.Public().(ed25519.PublicKey)) {
		return db.RootResetManifest{}, errors.New("root reset signing key does not match pinned key")
	}
	digest, err := db.RootResetSnapshotDigest(snapshot)
	if err != nil {
		return db.RootResetManifest{}, err
	}
	manifest.SnapshotDigest = digest
	canonical, err := db.RootResetSigningBytes(manifest)
	if err != nil {
		return db.RootResetManifest{}, err
	}
	manifest.Signature = ed25519.Sign(private, canonical)
	return manifest, nil
}

// RelayResetStore is the native atomic checkpoint capability used by the
// existing federation transport and runner.
type RelayResetStore interface {
	CreateRelayReset(context.Context, string, db.RootAttributionSigner) (db.RelayResetCheckpoint, error)
	InstallRelayReset(context.Context, string, db.RootResetManifest, db.RootResetSnapshot, db.RelayResetTranslation) error
}

// RelayResetBootstrapStore detects history that requires a signed snapshot.
type RelayResetBootstrapStore interface {
	RelayEnrollmentNeedsReset(context.Context, string) (bool, error)
}

// WithRelayRequestedEpoch carries the peer's requested namespace, never authority.
// Native storage validates it against the live grant and a retained checkpoint.
func WithRelayRequestedEpoch(ctx context.Context, epoch int64) context.Context {
	return context.WithValue(ctx, relayRequestedEpochKey{}, epoch)
}

type relayRequestedEpochKey struct{}

// RelayRequestedEpoch returns the requested namespace, never an authorization grant.
func RelayRequestedEpoch(ctx context.Context) int64 {
	epoch, _ := ctx.Value(relayRequestedEpochKey{}).(int64)
	return epoch
}

// RelayUpstreamEarlierEpoch identifies an earlier event namespace of this relay's upstream link.
func RelayUpstreamEarlierEpoch(grant db.FederationEnrollment, stream string, epoch int64) bool {
	return grant.ID == 0 && stream == db.RelayStreamEvent && epoch > 0 && epoch < grant.RelayResetEpoch
}
