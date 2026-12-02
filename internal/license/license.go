// Package license signs and verifies license.json (ADR 0004 in buildytech/vibechat-desktop): an Ed25519 signature over
// the exact bytes of a JSON payload, verified offline with the public keys embedded in the binary. A missing, invalid or
// foreign license never stops the product: Resolve returns base mode (regular-like limits, no paid content).
package license

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/buildytech/control-plane/schemas"
)

// Payload is what the license grants.
type Payload struct {
	SchemaVersion int       `json:"schemaVersion"`
	Tier          string    `json:"tier"`
	Host          string    `json:"host"`
	IssuedAt      time.Time `json:"issuedAt"`
	UpdatesUntil  time.Time `json:"updatesUntil"`
	Licensee      string    `json:"licensee"`
	Features      []string  `json:"features"`
	MaxUsers      int       `json:"maxUsers"`
	CursorSdk     string    `json:"cursorSdk"`
}

// File is license.json.
type File struct {
	Payload   string `json:"payload"`
	KeyID     string `json:"keyId"`
	Signature string `json:"signature"`
}

// Defaults returns the payload of a tier (ADR 0004 section 1): regular is one user with the owner's own Cursor key,
// extended is unlimited users with per-tenant own keys.
func Defaults(tier, host string, issued time.Time, days int, licensee string) (Payload, error) {
	p := Payload{SchemaVersion: 1, Tier: tier, Host: strings.ToLower(host), IssuedAt: issued.UTC().Truncate(time.Second),
		Licensee: licensee, Features: []string{"updates", "support", "content-channel"}}
	p.UpdatesUntil = p.IssuedAt.AddDate(0, 0, days)
	switch tier {
	case "regular":
		p.MaxUsers, p.CursorSdk = 1, "owner"
	case "extended":
		p.MaxUsers, p.CursorSdk = 0, "byok"
	default:
		return p, fmt.Errorf("tier must be regular or extended, not %q", tier)
	}
	return p, nil
}

var (
	schemaOnce sync.Once
	fileSchema *jsonschema.Schema
	paySchema  *jsonschema.Schema
	schemaErr  error
)

func compiled() (*jsonschema.Schema, *jsonschema.Schema, error) {
	schemaOnce.Do(func() {
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schemas.License))
		if err != nil {
			schemaErr = err
			return
		}
		c := jsonschema.NewCompiler()
		c.AssertFormat()
		if schemaErr = c.AddResource("license.schema.json", doc); schemaErr != nil {
			return
		}
		if fileSchema, schemaErr = c.Compile("license.schema.json"); schemaErr != nil {
			return
		}
		paySchema, schemaErr = c.Compile("license.schema.json#/$defs/payload")
	})
	return fileSchema, paySchema, schemaErr
}

func validate(s *jsonschema.Schema, raw []byte, what string) error {
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if err := s.Validate(inst); err != nil {
		return fmt.Errorf("%s does not match the schema: %v", what, err)
	}
	return nil
}

// Issue signs p with priv under keyID and returns license.json.
func Issue(priv ed25519.PrivateKey, keyID string, p Payload) ([]byte, error) {
	fs, ps, err := compiled()
	if err != nil {
		return nil, err
	}
	pay, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	if err := validate(ps, pay, "license payload"); err != nil {
		return nil, err
	}
	f := File{Payload: string(pay), KeyID: keyID, Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(priv, pay))}
	out, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := validate(fs, out, "license.json"); err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

// Verify checks raw against the trusted keys and returns the payload. It does not look at the host or the dates.
func Verify(raw []byte, keys map[string]ed25519.PublicKey) (*Payload, string, error) {
	fs, ps, err := compiled()
	if err != nil {
		return nil, "", err
	}
	if err := validate(fs, raw, "license.json"); err != nil {
		return nil, "", err
	}
	var f File
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, "", err
	}
	pub, ok := keys[f.KeyID]
	if !ok {
		return nil, f.KeyID, fmt.Errorf("license.json: unknown signing key %q", f.KeyID)
	}
	sig, err := base64.StdEncoding.DecodeString(f.Signature)
	if err != nil || !ed25519.Verify(pub, []byte(f.Payload), sig) {
		return nil, f.KeyID, errors.New("license.json: the signature does not verify")
	}
	if err := validate(ps, []byte(f.Payload), "license payload"); err != nil {
		return nil, f.KeyID, err
	}
	var p Payload
	dec := json.NewDecoder(strings.NewReader(f.Payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return nil, f.KeyID, err
	}
	return &p, f.KeyID, nil
}

// Effective is what the server enforces.
type Effective struct {
	Tier         string    `json:"tier"` // regular | extended | base
	Base         bool      `json:"base"`
	Reason       string    `json:"reason,omitempty"` // why base mode
	MaxUsers     int       `json:"maxUsers"`         // 0 = unlimited
	CursorSdk    string    `json:"cursorSdk"`
	Features     []string  `json:"features"`
	Host         string    `json:"host,omitempty"`
	Licensee     string    `json:"licensee,omitempty"`
	KeyID        string    `json:"keyId,omitempty"`
	Test         bool      `json:"test,omitempty"` // signed with a TEST key
	UpdatesUntil time.Time `json:"updatesUntil,omitempty"`
}

// BaseMode is the unlicensed mode: it works, with regular-like limits and without paid content and updates.
func BaseMode(reason string) Effective {
	return Effective{Tier: "base", Base: true, Reason: reason, MaxUsers: 1, CursorSdk: "none", Features: []string{}}
}

// Has reports a feature.
func (e Effective) Has(f string) bool { return slices.Contains(e.Features, f) }

// AllowsAnotherUser reports whether one more user fits (existing users never lose access).
func (e Effective) AllowsAnotherUser(existing int) bool {
	return e.MaxUsers == 0 || existing < e.MaxUsers
}

// UpdatesCover reports whether a version released at released is covered by the update period.
func (e Effective) UpdatesCover(released time.Time) bool {
	return !e.Base && (released.IsZero() || !released.After(e.UpdatesUntil))
}

// HostMatches compares the licensed host with the edition's host (empty edition host: private install).
func HostMatches(licensed, host string) bool {
	return licensed == "*" || host == "" || strings.EqualFold(licensed, host)
}

// Resolve reads path and returns what to enforce; it never fails. host is the edition's appDomain, released the
// build date of this binary (zero when unknown).
func Resolve(path, host string, released time.Time) Effective {
	if path == "" {
		return BaseMode("no license file (CP_LICENSE)")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return BaseMode("license file: " + err.Error())
	}
	return ResolveBytes(raw, host, released, Trusted())
}

// ResolveBytes is Resolve for bytes and an explicit key set.
func ResolveBytes(raw []byte, host string, released time.Time, keys map[string]ed25519.PublicKey) Effective {
	p, kid, err := Verify(raw, keys)
	if err != nil {
		return BaseMode(err.Error())
	}
	if !HostMatches(p.Host, host) {
		return BaseMode(fmt.Sprintf("the license is for %q, this installation is %q", p.Host, host))
	}
	e := Effective{Tier: p.Tier, MaxUsers: p.MaxUsers, CursorSdk: p.CursorSdk, Features: p.Features, Host: p.Host,
		Licensee: p.Licensee, KeyID: kid, Test: strings.HasPrefix(kid, "TEST"), UpdatesUntil: p.UpdatesUntil}
	if !released.IsZero() && released.After(p.UpdatesUntil) {
		b := BaseMode(fmt.Sprintf("this version was released on %s, after the license's updates period (until %s): run an earlier version or renew",
			released.Format("2006-01-02"), p.UpdatesUntil.Format("2006-01-02")))
		b.Licensee, b.UpdatesUntil = p.Licensee, p.UpdatesUntil
		return b
	}
	return e
}

// Keygen makes a signing key pair.
func Keygen() (ed25519.PublicKey, ed25519.PrivateKey, error) { return ed25519.GenerateKey(rand.Reader) }

// KeyFile is the on-disk form of a key (private: 0600, never in a repository).
type KeyFile struct {
	KeyID      string `json:"keyId"`
	PublicKey  string `json:"publicKey"`
	PrivateKey string `json:"privateKey,omitempty"` // base64 seed
}

// LoadPrivate reads a private key file.
func LoadPrivate(path string) (string, ed25519.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", nil, err
	}
	var k KeyFile
	if err := json.Unmarshal(raw, &k); err != nil {
		return "", nil, fmt.Errorf("%s: %w", path, err)
	}
	seed, err := base64.StdEncoding.DecodeString(k.PrivateKey)
	if err != nil || len(seed) != ed25519.SeedSize || k.KeyID == "" {
		return "", nil, fmt.Errorf("%s: not a private key file", path)
	}
	return k.KeyID, ed25519.NewKeyFromSeed(seed), nil
}
