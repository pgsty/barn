package image

import (
	"bytes"
	"crypto/mldsa"
	"crypto/sha512"
	"crypto/x509"
	_ "embed"
	"encoding/pem"
	"errors"
	"fmt"
)

//go:embed official-key.pem
var officialPublicKeyPEM []byte

const catalogSignatureContext = "barn/catalog/v1"

func (m ManifestManager) keys() ([]*mldsa.PublicKey, error) {
	if m.Keys != nil {
		return m.Keys, nil
	}
	block, rest := pem.Decode(officialPublicKeyPEM)
	if block == nil || block.Type != "PUBLIC KEY" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, catalogIntegrity("catalog_signature", errors.New("this build has no valid official ML-DSA-87 public key"))
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, catalogIntegrity("catalog_signature", err)
	}
	key, ok := parsed.(*mldsa.PublicKey)
	if !ok || key.Parameters() != mldsa.MLDSA87() {
		return nil, catalogIntegrity("catalog_signature", errors.New("official public key must be ML-DSA-87"))
	}
	return []*mldsa.PublicKey{key}, nil
}

// The short ID is for the 1.x cache and JSON output. Verification always uses the full key.
func verifyManifest(keys []*mldsa.PublicKey, data, signature []byte) (string, error) {
	for _, key := range keys {
		if key.Parameters() == mldsa.MLDSA87() && mldsa.Verify(key, data, signature, &mldsa.Options{Context: catalogSignatureContext}) == nil {
			digest := sha512.Sum384(key.Bytes())
			return fmt.Sprintf("%X", digest[:8]), nil
		}
	}
	return "", catalogIntegrity("catalog_signature", errors.New("official ML-DSA-87 catalog signature does not verify"))
}
