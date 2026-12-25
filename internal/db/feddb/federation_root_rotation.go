package feddb

import (
	"crypto/ed25519"
	"errors"

	"go.kenn.io/kata/internal/db"
)

// SignRootKeyTransition signs an exact replacement key with the currently pinned root key.
func SignRootKeyTransition(pin, next db.RootKeyPin, private ed25519.PrivateKey) (db.RootKeyTransition, error) {
	if len(private) != ed25519.PrivateKeySize || db.RootPublicKeyID(private.Public().(ed25519.PublicKey)) != pin.KeyID {
		return db.RootKeyTransition{}, errors.New("rotation signing key does not match pinned root")
	}
	transition := db.RootKeyTransition{Version: 1, PreviousKeyID: pin.KeyID, Next: next}
	canonical, err := db.RootTransitionBytes(pin, transition)
	if err != nil {
		return db.RootKeyTransition{}, err
	}
	transition.Signature = ed25519.Sign(private, canonical)
	return transition, nil
}
