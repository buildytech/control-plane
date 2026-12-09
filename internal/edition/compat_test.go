package edition

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

func example(t *testing.T, profile string) map[string]any {
	t.Helper()
	name := profile
	if profile == "private-server" {
		name = "private-browser"
	}
	raw, err := os.ReadFile("../../examples/" + name + ".edition.json")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m["profile"] = profile
	return m
}

// TestMatrix is the profile x tier matrix of ADR 0004: every combination has a passing and a failing example, or only
// a failing one when the tier cannot run the profile. want is the rule id that must fail ("" = passes).
func TestMatrix(t *testing.T) {
	type tc struct {
		profile, tier string
		pass          bool
		patch         func(m map[string]any)
		lic           *LicenseFacts
		want          string
	}
	host := func(m map[string]any) string { return m["branding"].(map[string]any)["appDomain"].(string) }
	var cases []tc
	for _, p := range []string{"private-server", "private-browser", "saas-ru", "saas-eu"} {
		for _, tier := range []string{"regular", "extended"} {
			allowed := slices.Contains(ProfileTiers[p], tier)
			if allowed {
				cases = append(cases, tc{p, tier, true, nil, &LicenseFacts{Tier: tier}, ""})
				// failing: a license for another host
				cases = append(cases, tc{p, tier, false, nil, &LicenseFacts{Tier: tier, Host: "other.example.org"}, "license-host"})
			} else {
				cases = append(cases, tc{p, tier, false, nil, nil, "profile-tier"})
				cases = append(cases, tc{p, tier, false, func(m map[string]any) { delete(m, "license") }, &LicenseFacts{Tier: tier}, "license-tier"})
			}
		}
	}
	for _, c := range cases {
		name := c.profile + "/" + c.tier
		m := example(t, c.profile)
		m["license"] = c.tier
		if c.patch != nil {
			c.patch(m)
		}
		if c.lic != nil && c.lic.Host == "" {
			c.lic.Host = host(m)
		}
		raw, _ := json.Marshal(m)
		var e Edition
		if err := json.Unmarshal(raw, &e); err != nil {
			t.Fatal(err)
		}
		if _, err := Parse(raw); c.pass && err != nil {
			t.Errorf("%s: parse: %v", name, err)
		}
		ps := Check(&e, c.lic)
		if c.pass && len(ps) > 0 {
			t.Errorf("%s: want pass, got %v", name, ps.Err())
		}
		if !c.pass {
			var ids []string
			for _, p := range ps {
				ids = append(ids, p.Rule)
				if p.Hint == "" || p.Error == "" {
					t.Errorf("%s: rule %s without error or hint", name, p.Rule)
				}
			}
			if !slices.Contains(ids, c.want) {
				t.Errorf("%s: want rule %s, got %v", name, c.want, ids)
			}
		}
	}
	if len(cases) != 16 {
		t.Fatalf("matrix has %d cases", len(cases))
	}
}

func TestRegularSaaSRefusedAtParse(t *testing.T) {
	m := example(t, "saas-ru")
	m["license"] = "regular"
	raw, _ := json.Marshal(m)
	_, err := Parse(raw)
	if err == nil || !strings.Contains(err.Error(), "profile-tier") || !strings.Contains(err.Error(), "hint:") {
		t.Fatalf("want profile-tier with a hint, got %v", err)
	}
}

func TestSecurityField(t *testing.T) {
	for _, lvl := range []string{"basic", "hardware", "max"} {
		m := example(t, "saas-eu")
		m["security"] = lvl
		raw, _ := json.Marshal(m)
		e, err := Parse(raw)
		if err != nil || e.SecurityLevel() != lvl {
			t.Fatalf("%s: %v", lvl, err)
		}
	}
	m := example(t, "saas-eu")
	m["security"] = "paranoid"
	raw, _ := json.Marshal(m)
	if _, err := Parse(raw); err == nil {
		t.Fatal("unknown security level accepted")
	}
	delete(m, "security")
	raw, _ = json.Marshal(m)
	if e, err := Parse(raw); err != nil || e.SecurityLevel() != "basic" {
		t.Fatalf("default: %v", err)
	}
}

func TestMigrate(t *testing.T) {
	m := example(t, "saas-eu")
	delete(m, "schemaVersion")
	raw, _ := json.Marshal(m)
	out, from, changed, err := Migrate(raw)
	if err != nil || from != 0 || !changed || !strings.Contains(string(out), `"schemaVersion": 1`) {
		t.Fatalf("v0: %v %d %v", err, from, changed)
	}
	if _, _, changed, err := Migrate(out); err != nil || changed {
		t.Fatalf("current: %v %v", err, changed)
	}
	m["schemaVersion"] = 1
	m["channel"] = "canary"
	raw, _ = json.Marshal(m)
	if out, _, changed, err := Migrate(raw); err != nil || !changed || !strings.Contains(string(out), `"channel": "edge"`) {
		t.Fatalf("canary: %v %v", err, changed)
	}
	m["schemaVersion"] = 9
	raw, _ = json.Marshal(m)
	if _, _, _, err := Migrate(raw); err == nil || !strings.Contains(err.Error(), "update control-plane") {
		t.Fatalf("future: %v", err)
	}
}

func TestCursorOnlyAllowsEmptyProviders(t *testing.T) {
	m := example(t, "private-browser")
	m["runtimes"] = []any{"cursor-sdk"}
	m["providers"] = []any{}
	m["cursorSdk"] = map[string]any{"keyEnv": "CURSOR_API_KEY"}
	raw, _ := json.Marshal(m)
	e, err := Parse(raw)
	if err != nil {
		t.Fatalf("cursor-only: %v", err)
	}
	if !e.HasRuntime("cursor-sdk") || e.HasRuntime("pi") || len(e.Providers) != 0 || e.CursorSDKKey() != CursorSDKKeyEnv {
		t.Fatalf("cursor-only shape: %+v", e)
	}
}

func TestPiOnlyHasNoCursorSdk(t *testing.T) {
	m := example(t, "private-browser")
	m["runtimes"] = []any{"pi"}
	delete(m, "cursorSdk")
	raw, _ := json.Marshal(m)
	e, err := Parse(raw)
	if err != nil {
		t.Fatalf("pi-only: %v", err)
	}
	if e.HasRuntime("cursor-sdk") || e.CursorSDKKey() != "" || e.CursorSdk != nil {
		t.Fatalf("pi-only still has cursor: %+v", e)
	}
}

func TestCursorSdkRequiredAndExactName(t *testing.T) {
	m := example(t, "private-browser")
	delete(m, "cursorSdk")
	raw, _ := json.Marshal(m)
	if _, err := Parse(raw); err == nil {
		t.Fatal("cursor-sdk without cursorSdk accepted")
	}
	m["cursorSdk"] = map[string]any{"keyEnv": "VIBECHAT_CURSOR_KEY"}
	raw, _ = json.Marshal(m)
	if _, err := Parse(raw); err == nil {
		t.Fatal("wrong keyEnv accepted")
	}
	m["runtimes"] = []any{"pi"}
	m["cursorSdk"] = map[string]any{"keyEnv": "CURSOR_API_KEY"}
	raw, _ = json.Marshal(m)
	if _, err := Parse(raw); err == nil {
		t.Fatal("cursorSdk without the runtime accepted")
	}
}

func TestBothRuntimes(t *testing.T) {
	m := example(t, "private-browser")
	m["runtimes"] = []any{"pi", "cursor-sdk"}
	m["cursorSdk"] = map[string]any{"keyEnv": "CURSOR_API_KEY"}
	raw, _ := json.Marshal(m)
	e, err := Parse(raw)
	if err != nil || !e.HasRuntime("pi") || !e.HasRuntime("cursor-sdk") {
		t.Fatalf("both: %v %+v", err, e)
	}
}

func TestGigaChatProvider(t *testing.T) {
	giga := map[string]any{
		"id": "gigachat", "label": "GigaChat", "jurisdiction": "ru", "baseUrl": "https://api.giga.chat/v1",
		"keyEnv": "VIBECHAT_GIGACHAT_AUTH_KEY", "gigachat": map[string]any{"scope": "GIGACHAT_API_PERS"},
		"models": []any{map[string]any{"id": "gigachat-2-max", "label": "GigaChat 2 Max", "upstream": "GigaChat-2-Max", "contextWindow": 131072, "maxTokens": 8192}},
	}
	parse := func(profile string, mut func(p map[string]any)) error {
		m := example(t, profile)
		p := map[string]any{}
		for k, v := range giga {
			p[k] = v
		}
		mut(p)
		m["contour"] = "ru"
		m["dataRegion"] = "ru"
		m["runtimes"] = []any{"pi"}
		delete(m, "cursorSdk")
		m["providers"] = []any{p}
		raw, _ := json.Marshal(m)
		_, err := Parse(raw)
		return err
	}
	if err := parse("private-server", func(map[string]any) {}); err != nil {
		t.Fatalf("private gigachat: %v", err)
	}
	for name, c := range map[string]struct {
		profile string
		mut     func(p map[string]any)
	}{
		"saas":         {"saas-ru", func(map[string]any) {}},
		"key name":     {"private-server", func(p map[string]any) { p["keyEnv"] = "VIBECHAT_SBER_KEY" }},
		"jurisdiction": {"private-server", func(p map[string]any) { p["jurisdiction"] = "eu" }},
		"scope":        {"private-server", func(p map[string]any) { p["gigachat"] = map[string]any{"scope": "ANY"} }},
		"extra field":  {"private-server", func(p map[string]any) { p["gigachat"] = map[string]any{"scope": "GIGACHAT_API_PERS", "ca": "x"} }},
	} {
		if err := parse(c.profile, c.mut); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
