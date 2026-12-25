package db

import (
	"crypto/ed25519"
	"encoding/json/v2"
	"errors"
)

// RootKeyTransition authorizes an exact replacement key without replacing the
// project's root identity. Old public keys remain available for historical proof.
type RootKeyTransition struct {
	Version       int        `json:"version"`
	PreviousKeyID string     `json:"previous_key_id"`
	Next          RootKeyPin `json:"next"`
	Signature     []byte     `json:"signature,omitzero"`
}

// RootTransitionBytes checks a key rotation and returns the bytes that its
// signature covers.
func RootTransitionBytes(pin RootKeyPin, transition RootKeyTransition) ([]byte, error) {
	if err := ValidateRootKeyPin(pin); err != nil {
		return nil, err
	}
	if err := ValidateRootKeyPin(transition.Next); err != nil {
		return nil, err
	}
	if transition.Version != 1 || transition.PreviousKeyID != pin.KeyID || transition.Next.ProjectUID != pin.ProjectUID || transition.Next.AuthorityUID != pin.AuthorityUID {
		return nil, errors.New("root key transition changes enrolled authority")
	}
	transition.Signature = nil
	return json.Marshal(struct {
		Domain     string            `json:"domain"`
		Transition RootKeyTransition `json:"transition"`
	}{Domain: "kata.root-key-transition.v1", Transition: transition})
}

// VerifyRootKeyTransition verifies replacement-key identity and the current root signature.
func VerifyRootKeyTransition(pin RootKeyPin, transition RootKeyTransition) error {
	canonical, err := RootTransitionBytes(pin, transition)
	if err != nil {
		return err
	}
	if len(transition.Signature) != ed25519.SignatureSize || !ed25519.Verify(ed25519.PublicKey(pin.PublicKey), canonical, transition.Signature) {
		return errors.New("invalid root key transition signature")
	}
	return nil
}

// RootKeyTransitionMetadataPrefix scopes public rotation records in the existing
// metadata table. Project exports must not include another project's history.
const RootKeyTransitionMetadataPrefix = "federation.root_key_transition."

// RootKeyTransitionMetadataKey names the retained transition by project and replacement key.
func RootKeyTransitionMetadataKey(transition RootKeyTransition) string {
	return RootKeyTransitionMetadataPrefix + transition.Next.ProjectUID + "." + transition.Next.KeyID
}
