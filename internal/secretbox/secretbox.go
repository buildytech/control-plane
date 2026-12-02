// Package secretbox encrypts secrets kept in the database (login provider client secrets, ADR 0004 section 4) with
// AES-256-GCM under CP_MASTER_KEY, so a copy of the database alone does not reveal them.
package secretbox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
)

const prefix = "enc:v1:"

// Key parses CP_MASTER_KEY (32 bytes, base64). When it is empty the key is derived from fallback (the control plane's
// secret file) and derived is true: still encrypted at rest, but the key sits next to the data.
func Key(env string, fallback []byte) (key []byte, derived bool, err error) {
	if env == "" {
		m := hmac.New(sha256.New, fallback)
		m.Write([]byte("control-plane master key v1"))
		return m.Sum(nil), true, nil
	}
	k, err := base64.StdEncoding.DecodeString(strings.TrimSpace(env))
	if err != nil || len(k) != 32 {
		return nil, false, errors.New("CP_MASTER_KEY: 32 random bytes in base64 (openssl rand -base64 32)")
	}
	return k, false, nil
}

// Seal encrypts plain; an empty value stays empty.
func Seal(key []byte, plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	g, err := gcm(key)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, g.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return prefix + base64.StdEncoding.EncodeToString(g.Seal(nonce, nonce, []byte(plain), nil)), nil
}

// Open decrypts a sealed value. A value without the prefix is a legacy plain value and is returned as is.
func Open(key []byte, v string) (string, error) {
	if !strings.HasPrefix(v, prefix) {
		return v, nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(v, prefix))
	if err != nil {
		return "", err
	}
	g, err := gcm(key)
	if err != nil {
		return "", err
	}
	if len(raw) < g.NonceSize() {
		return "", errors.New("secretbox: short value")
	}
	out, err := g.Open(nil, raw[:g.NonceSize()], raw[g.NonceSize():], nil)
	if err != nil {
		return "", errors.New("secretbox: cannot decrypt (wrong CP_MASTER_KEY?)")
	}
	return string(out), nil
}

// Sealed reports whether v is encrypted.
func Sealed(v string) bool { return strings.HasPrefix(v, prefix) }

func gcm(key []byte) (cipher.AEAD, error) {
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}
