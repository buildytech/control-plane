// Package contextreg implements the Control Plane's vendor-agnostic MCP Context
// Provider registry validation and resolution logic. Workspaces declare external
// MCP endpoints with read-only defaults, explicit egress host allowlists, and
// secret references (never raw secrets). Resolve produces caller-neutral
// descriptors ready to pass into any Execution Plane session.
package contextreg

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

var (
	namePattern      = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$")
	secretRefPattern = regexp.MustCompile("^[A-Za-z_][A-Za-z0-9_.:-]{0,127}$")
)

// Provider is a workspace-scoped MCP context provider registration.
type Provider struct {
	ID            string   `json:"id,omitempty"`
	WorkspaceID   string   `json:"workspaceId,omitempty"`
	Name          string   `json:"name"`
	URL           string   `json:"url"`
	EgressHosts   []string `json:"egressHosts,omitempty"`
	AllowedTools  []string `json:"allowedTools,omitempty"`
	ReadOnly      bool     `json:"readOnly"`
	AuthSecretRef string   `json:"authSecretRef,omitempty"`
	Enabled       bool     `json:"enabled"`
}

// ScopedDescriptor is a caller-neutral MCP endpoint descriptor safe to pass to an Execution Plane session.
type ScopedDescriptor struct {
	Name          string   `json:"name"`
	URL           string   `json:"url"`
	AllowedTools  []string `json:"allowedTools,omitempty"`
	ReadOnly      bool     `json:"readOnly"`
	AuthSecretRef string   `json:"authSecretRef,omitempty"`
}

// ResolvedContext is the normalized set of active MCP descriptors and their deduplicated egress hosts.
type ResolvedContext struct {
	Providers   []ScopedDescriptor `json:"providers"`
	EgressHosts []string           `json:"egressHosts"`
}

// Validate normalizes and validates a Provider registration in place.
func (p *Provider) Validate() error {
	if p == nil {
		return errors.New("contextreg: provider is nil")
	}
	p.Name = strings.TrimSpace(p.Name)
	if !namePattern.MatchString(p.Name) {
		return fmt.Errorf("contextreg: invalid provider name %q", p.Name)
	}

	p.URL = strings.TrimSpace(p.URL)
	if p.URL == "" {
		return errors.New("contextreg: url is required")
	}
	u, err := url.Parse(p.URL)
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return fmt.Errorf("contextreg: invalid url %q", p.URL)
	}
	if u.User != nil {
		return errors.New("contextreg: embedded credentials in url are forbidden; use authSecretRef")
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	switch scheme {
	case "https":
		// allowed
	case "http":
		if !isLoopbackHost(host) {
			return fmt.Errorf("contextreg: http url is only allowed for loopback hosts, got %q", host)
		}
	default:
		return fmt.Errorf("contextreg: unsupported url scheme %q (expected https or loopback http)", scheme)
	}

	p.AuthSecretRef = strings.TrimSpace(p.AuthSecretRef)
	if p.AuthSecretRef != "" && !secretRefPattern.MatchString(p.AuthSecretRef) {
		return fmt.Errorf("contextreg: invalid authSecretRef %q", p.AuthSecretRef)
	}

	if len(p.EgressHosts) == 0 {
		p.EgressHosts = []string{host}
	} else {
		cleanHosts := make([]string, 0, len(p.EgressHosts))
		seen := map[string]struct{}{}
		for _, raw := range p.EgressHosts {
			h := strings.ToLower(strings.TrimSpace(raw))
			if h == "" {
				continue
			}
			if strings.ContainsAny(h, " /:@?#\\") {
				return fmt.Errorf("contextreg: invalid egress host %q", raw)
			}
			if _, ok := seen[h]; !ok {
				seen[h] = struct{}{}
				cleanHosts = append(cleanHosts, h)
			}
		}
		if len(cleanHosts) == 0 {
			cleanHosts = []string{host}
		}
		sort.Strings(cleanHosts)
		p.EgressHosts = cleanHosts
	}

	if len(p.AllowedTools) > 0 {
		cleanTools := make([]string, 0, len(p.AllowedTools))
		seen := map[string]struct{}{}
		for _, raw := range p.AllowedTools {
			t := strings.TrimSpace(raw)
			if t == "" {
				continue
			}
			if _, ok := seen[t]; !ok {
				seen[t] = struct{}{}
				cleanTools = append(cleanTools, t)
			}
		}
		sort.Strings(cleanTools)
		p.AllowedTools = cleanTools
	}

	return nil
}

// Resolve filters enabled providers, validates them, and returns a deterministic,
// caller-neutral list of ScopedDescriptors alongside a deduplicated egress allowlist.
func Resolve(providers []Provider) (ResolvedContext, error) {
	out := ResolvedContext{
		Providers:   []ScopedDescriptor{},
		EgressHosts: []string{},
	}
	egressSet := map[string]struct{}{}
	for _, raw := range providers {
		if !raw.Enabled {
			continue
		}
		p := raw
		if err := p.Validate(); err != nil {
			return ResolvedContext{}, fmt.Errorf("provider %q: %w", raw.Name, err)
		}
		out.Providers = append(out.Providers, ScopedDescriptor{
			Name:          p.Name,
			URL:           p.URL,
			AllowedTools:  append([]string(nil), p.AllowedTools...),
			ReadOnly:      p.ReadOnly,
			AuthSecretRef: p.AuthSecretRef,
		})
		for _, h := range p.EgressHosts {
			egressSet[h] = struct{}{}
		}
	}
	sort.Slice(out.Providers, func(i, j int) bool {
		return out.Providers[i].Name < out.Providers[j].Name
	})
	for h := range egressSet {
		out.EgressHosts = append(out.EgressHosts, h)
	}
	sort.Strings(out.EgressHosts)
	return out, nil
}

func isLoopbackHost(host string) bool {
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}
