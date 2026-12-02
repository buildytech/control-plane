package license

import (
	"crypto/ed25519"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func issue(t *testing.T, tier, host string, days int) ([]byte, map[string]ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := Keygen()
	if err != nil {
		t.Fatal(err)
	}
	p, err := Defaults(tier, host, time.Now(), days, "envato-0001")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := Issue(priv, "UNIT-1", p)
	if err != nil {
		t.Fatal(err)
	}
	return raw, map[string]ed25519.PublicKey{"UNIT-1": pub}, priv
}

func TestTiers(t *testing.T) {
	raw, keys, _ := issue(t, "regular", "app.example.com", 365)
	e := ResolveBytes(raw, "app.example.com", time.Time{}, keys)
	if e.Base || e.Tier != "regular" || e.MaxUsers != 1 || e.CursorSdk != "owner" || !e.Has("updates") {
		t.Fatalf("regular: %+v", e)
	}
	if !e.AllowsAnotherUser(0) || e.AllowsAnotherUser(1) {
		t.Fatal("regular must allow exactly one user")
	}
	raw, keys, _ = issue(t, "extended", "app.example.com", 365)
	e = ResolveBytes(raw, "APP.example.com", time.Time{}, keys)
	if e.Base || e.MaxUsers != 0 || e.CursorSdk != "byok" || !e.AllowsAnotherUser(1000) {
		t.Fatalf("extended: %+v", e)
	}
}

func TestBaseMode(t *testing.T) {
	raw, keys, _ := issue(t, "extended", "app.example.com", 365)
	cases := map[string]func() Effective{
		"missing":      func() Effective { return Resolve("", "app.example.com", time.Time{}) },
		"unreadable":   func() Effective { return Resolve("/nonexistent/license.json", "app.example.com", time.Time{}) },
		"foreign host": func() Effective { return ResolveBytes(raw, "other.example.com", time.Time{}, keys) },
		"unknown key":  func() Effective { return ResolveBytes(raw, "app.example.com", time.Time{}, Trusted()) },
		"tampered": func() Effective {
			var f File
			_ = json.Unmarshal(raw, &f)
			f.Payload = strings.Replace(f.Payload, `"maxUsers":0`, `"maxUsers":5`, 1)
			b, _ := json.Marshal(f)
			return ResolveBytes(b, "app.example.com", time.Time{}, keys)
		},
		"garbage":           func() Effective { return ResolveBytes([]byte("{"), "app.example.com", time.Time{}, keys) },
		"released too late": func() Effective { return ResolveBytes(raw, "app.example.com", time.Now().AddDate(2, 0, 0), keys) },
	}
	for name, f := range cases {
		e := f()
		if !e.Base || e.MaxUsers != 1 || e.CursorSdk != "none" || len(e.Features) != 0 || e.Reason == "" {
			t.Errorf("%s: want base mode, got %+v", name, e)
		}
	}
}

func TestExpiredUpdatesKeepRunning(t *testing.T) {
	pub, priv, _ := Keygen()
	p, _ := Defaults("extended", "app.example.com", time.Now().AddDate(-2, 0, 0), 365, "envato-0002")
	raw, err := Issue(priv, "UNIT-1", p)
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]ed25519.PublicKey{"UNIT-1": pub}
	// a version released inside the period keeps its full license after the period ends
	e := ResolveBytes(raw, "app.example.com", time.Now().AddDate(-1, -6, 0), keys)
	if e.Base || e.MaxUsers != 0 {
		t.Fatalf("want the full license, got %+v", e)
	}
	if e.UpdatesCover(time.Now()) {
		t.Fatal("a version released today is not covered")
	}
}

func TestIssueRefusesBadPayloads(t *testing.T) {
	_, priv, _ := Keygen()
	p, _ := Defaults("regular", "app.example.com", time.Now(), 365, "envato-0003")
	p.MaxUsers = 3
	if _, err := Issue(priv, "UNIT-1", p); err == nil {
		t.Fatal("regular with 3 users accepted")
	}
	p, _ = Defaults("extended", "app.example.com", time.Now(), 365, "Jane Doe <jane@example.com>")
	if _, err := Issue(priv, "UNIT-1", p); err == nil {
		t.Fatal("personal data accepted as licensee")
	}
	if _, err := Defaults("platinum", "x", time.Now(), 1, "a"); err == nil {
		t.Fatal("unknown tier accepted")
	}
}

func TestEmbeddedTestKey(t *testing.T) {
	k := Trusted()
	if len(k["TEST-2026-1"]) != ed25519.PublicKeySize {
		t.Fatal("the TEST public key is not embedded")
	}
}
