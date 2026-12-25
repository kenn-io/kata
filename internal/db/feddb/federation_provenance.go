package feddb

import (
	"crypto/ed25519"
	"errors"

	"go.kenn.io/kata/internal/db"
)

// SignRootReceipt returns a signed copy. The caller must derive the accountable
// actor from authenticated ingress before calling; source labels grant no access.
func SignRootReceipt(receipt db.AttributionReceipt, privateKey ed25519.PrivateKey) (db.AttributionReceipt, error) {
	if len(privateKey) != ed25519.PrivateKeySize {
		return db.AttributionReceipt{}, errors.New("invalid root private key")
	}
	if receipt.KeyID != db.RootPublicKeyID(privateKey.Public().(ed25519.PublicKey)) {
		return db.AttributionReceipt{}, errors.New("root signing key does not match key ID")
	}
	canonical, err := db.ReceiptSigningBytes(receipt)
	if err != nil {
		return db.AttributionReceipt{}, err
	}
	receipt.AcceptedAt = receipt.AcceptedAt.UTC()
	receipt.Signature = ed25519.Sign(privateKey, canonical)
	return receipt, nil
}
