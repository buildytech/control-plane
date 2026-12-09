package edition

import (
	"fmt"
	"slices"
	"strings"
)

// LicenseFacts is what the compatibility table needs from a verified license file (package license).
type LicenseFacts struct {
	Tier string // regular | extended
	Host string // appDomain or *
}

// Problem is one failed compatibility rule: a clear error and a hint how to fix it.
type Problem struct {
	Rule  string `json:"rule"`
	Error string `json:"error"`
	Hint  string `json:"hint"`
	// License: the problem is in the license, not the edition; the server runs in base mode instead of refusing.
	License bool `json:"license,omitempty"`
}

func (p Problem) String() string { return p.Rule + ": " + p.Error + " (hint: " + p.Hint + ")" }

// Problems is the result of Check.
type Problems []Problem

// Err joins the problems into one error, nil when there are none.
func (ps Problems) Err() error {
	if len(ps) == 0 {
		return nil
	}
	var b []string
	for _, p := range ps {
		b = append(b, p.String())
	}
	return fmt.Errorf("%s", strings.Join(b, "; "))
}

// Edition returns the problems of the edition itself (not caused by the license file).
func (ps Problems) Edition() Problems {
	var out Problems
	for _, p := range ps {
		if !p.License {
			out = append(out, p)
		}
	}
	return out
}

// rule is one row of the compatibility table: the rules a JSON Schema cannot express (ADR 0004 section 5).
type rule struct {
	id      string
	license bool
	check   func(e *Edition, l *LicenseFacts) (bad bool, msg, hint string)
}

// TierOf is the tier the edition is checked against: the license file wins over the edition's own "license" field.
func TierOf(e *Edition, l *LicenseFacts) string {
	if l != nil && l.Tier != "" {
		return l.Tier
	}
	return e.License
}

// ProfileTiers says which license tiers may run a profile.
var ProfileTiers = map[string][]string{
	"private-server":  {"regular", "extended"},
	"private-browser": {"regular", "extended"},
	"saas-ru":         {"extended"},
	"saas-eu":         {"extended"},
}

var rules = []rule{
	{"profile-tier", false, func(e *Edition, l *LicenseFacts) (bool, string, string) {
		t := e.License
		if t == "" || slices.Contains(ProfileTiers[e.Profile], t) {
			return false, "", ""
		}
		return true, fmt.Sprintf("profile %s needs the %s license, the edition says %q", e.Profile, strings.Join(ProfileTiers[e.Profile], " or "), t),
			"set \"license\": \"extended\" for saas-ru or saas-eu, or choose private-server or private-browser for a regular license"
	}},
	{"license-tier", true, func(e *Edition, l *LicenseFacts) (bool, string, string) {
		if l == nil || slices.Contains(ProfileTiers[e.Profile], l.Tier) {
			return false, "", ""
		}
		return true, fmt.Sprintf("the license file is %s, profile %s needs %s", l.Tier, e.Profile, strings.Join(ProfileTiers[e.Profile], " or ")),
			"use an extended license for a SaaS profile; without a matching license the server runs in base mode"
	}},
	{"license-matches-edition", true, func(e *Edition, l *LicenseFacts) (bool, string, string) {
		if l == nil || e.License == "" || l.Tier == e.License {
			return false, "", ""
		}
		return true, fmt.Sprintf("edition.json says license %q, the license file is %q", e.License, l.Tier),
			"make \"license\" in edition.json match the purchased tier"
	}},
	{"license-host", true, func(e *Edition, l *LicenseFacts) (bool, string, string) {
		if l == nil || l.Host == "*" || e.Branding == nil || e.Branding.AppDomain == "" || strings.EqualFold(l.Host, e.Branding.AppDomain) {
			return false, "", ""
		}
		return true, fmt.Sprintf("the license is for host %q, the edition's appDomain is %q", l.Host, e.Branding.AppDomain),
			"set branding.appDomain to the licensed host, or ask for a license for the new host"
	}},
	{"cursor-sdk-saas", false, func(e *Edition, l *LicenseFacts) (bool, string, string) {
		if !e.SaaS() || !slices.Contains(e.Runtimes, "cursor-sdk") {
			return false, "", ""
		}
		return true, fmt.Sprintf("runtimes: cursor-sdk is not allowed in %s (the operator's Cursor key may not be resold)", e.Profile),
			"remove cursor-sdk: tenants use the provider gateway (pi); per-tenant own Cursor keys (byok, extended) are planned in ADR 0004"
	}},
	{"provider-unique", false, func(e *Edition, l *LicenseFacts) (bool, string, string) {
		seen := map[string]bool{}
		for _, p := range e.Providers {
			if seen[p.ID] {
				return true, fmt.Sprintf("providers: duplicate id %q", p.ID), "give every provider its own id"
			}
			seen[p.ID] = true
		}
		return false, "", ""
	}},
	{"ru-contour-jurisdiction", false, func(e *Edition, l *LicenseFacts) (bool, string, string) {
		if e.Contour != "ru" {
			return false, "", ""
		}
		for _, p := range e.Providers {
			if p.Jurisdiction != "ru" {
				return true, fmt.Sprintf("providers.%s: jurisdiction %q is outside the RU contour", p.ID, p.Jurisdiction),
					"in the RU contour use providers with jurisdiction ru (Cloud.ru, Yandex AI Studio, GigaChat)"
			}
		}
		return false, "", ""
	}},
	{"gigachat-provider", false, func(e *Edition, l *LicenseFacts) (bool, string, string) {
		n := 0
		for _, p := range e.Providers {
			if p.GigaChat == nil {
				continue
			}
			if n++; n > 1 {
				return true, "providers: more than one GigaChat provider", "keep one provider with a gigachat block"
			}
			if e.SaaS() {
				return true, fmt.Sprintf("providers.%s: GigaChat (its own OAuth) is not served by the provider gateway of %s", p.ID, e.Profile),
					"use Cloud.ru GigaChat (OpenAI-compatible) on SaaS; Sber GigaChat is for private profiles"
			}
			if p.KeyEnv != GigaChatKeyEnv {
				return true, fmt.Sprintf("providers.%s: the GigaChat authorization key is %s, not %s", p.ID, GigaChatKeyEnv, p.KeyEnv), "set keyEnv to " + GigaChatKeyEnv
			}
			if p.Jurisdiction != "ru" {
				return true, fmt.Sprintf("providers.%s: GigaChat is of the ru jurisdiction", p.ID), "set jurisdiction to ru"
			}
		}
		return false, "", ""
	}},
	{"oidc-issuers", false, func(e *Edition, l *LicenseFacts) (bool, string, string) {
		if e.SaaS() && e.Auth != nil && e.Auth.Kind == "oidc" && len(e.Auth.Issuers) == 0 {
			return true, "auth: oidc needs at least one issuer", "add an issuer, or use kind pocketbase and add providers in the cabinet after install"
		}
		return false, "", ""
	}},

	{"cursor-sdk-keyenv", false, func(e *Edition, l *LicenseFacts) (bool, string, string) {
		if !e.HasRuntime("cursor-sdk") {
			return false, "", ""
		}
		if e.CursorSdk == nil || e.CursorSdk.KeyEnv == "" {
			return true, "runtimes include cursor-sdk, but cursorSdk.keyEnv is missing",
				"add \"cursorSdk\": { \"keyEnv\": \"CURSOR_API_KEY\" } (the name the cursor-sdk-bridge process uses)"
		}
		if e.CursorSdk.KeyEnv != CursorSDKKeyEnv {
			return true, fmt.Sprintf("cursorSdk.keyEnv %q is not %s (the name the cursor-sdk-bridge process uses)", e.CursorSdk.KeyEnv, CursorSDKKeyEnv),
				"set cursorSdk.keyEnv to CURSOR_API_KEY"
		}
		return false, "", ""
	}},
	{"cursor-sdk-unused", false, func(e *Edition, l *LicenseFacts) (bool, string, string) {
		if e.CursorSdk == nil || e.HasRuntime("cursor-sdk") {
			return false, "", ""
		}
		return true, "cursorSdk is set, but runtimes do not include cursor-sdk",
			"add cursor-sdk to runtimes (private profiles only), or remove the cursorSdk block"
	}},
	{"pi-needs-providers", false, func(e *Edition, l *LicenseFacts) (bool, string, string) {
		if !e.HasRuntime("pi") || len(e.Providers) > 0 {
			return false, "", ""
		}
		return true, "runtimes include pi, but providers is empty (Pi agents need a model provider)",
			"add at least one provider, or choose Cursor SDK only (private profiles)"
	}},
}

// Check runs the compatibility table. l is nil when there is no verified license file.
func Check(e *Edition, l *LicenseFacts) Problems {
	var out Problems
	for _, r := range rules {
		if bad, msg, hint := r.check(e, l); bad {
			out = append(out, Problem{Rule: r.id, Error: msg, Hint: hint, License: r.license})
		}
	}
	return out
}

// Rules lists the rule ids (documentation, tests).
func Rules() []string {
	var ids []string
	for _, r := range rules {
		ids = append(ids, r.id)
	}
	return ids
}
