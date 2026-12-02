package license

import (
	"crypto/ed25519"
	"encoding/base64"
)

// trusted are the public keys this binary accepts, by keyId. Key ids starting with TEST are test keys: their private
// halves live only on the development box, licenses signed with them are for test stands and are never sold.
// Add the production key here (its private half offline) before the first sale; old keys stay for rotation.
var trusted = map[string]string{
	"TEST-2026-1": "9D2kbvpKUEYvaJyFEDnuMwW6GfdKfjIKzYcbSu2Azwo=", // TEST key: test stands only, never sold
}

// Trusted returns the embedded public keys.
func Trusted() map[string]ed25519.PublicKey {
	out := map[string]ed25519.PublicKey{}
	for id, b64 := range trusted {
		if k, err := base64.StdEncoding.DecodeString(b64); err == nil && len(k) == ed25519.PublicKeySize {
			out[id] = ed25519.PublicKey(k)
		}
	}
	return out
}
