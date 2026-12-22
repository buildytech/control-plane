package contextreg

import (
	"testing"
)

func TestProviderValidate_DefaultsAndRejections(t *testing.T) {
	// Valid HTTPS provider derives default egress host.
	p := Provider{
		Name:          "org-docs",
		URL:           "https://mcp.docs.example.com/v1/mcp",
		ReadOnly:      true,
		Enabled:       true,
		AuthSecretRef: "ORG_DOCS_TOKEN",
		AllowedTools:  []string{"search", "get_page", "search"},
	}
	if err := p.Validate(); err != nil {
		t.Fatalf("expected valid provider, got %v", err)
	}
	if len(p.EgressHosts) != 1 || p.EgressHosts[0] != "mcp.docs.example.com" {
		t.Fatalf("expected derived egress host, got %v", p.EgressHosts)
	}
	if len(p.AllowedTools) != 2 || p.AllowedTools[0] != "get_page" || p.AllowedTools[1] != "search" {
		t.Fatalf("expected sorted deduplicated tools, got %v", p.AllowedTools)
	}

	// Loopback HTTP is permitted for local MCP servers.
	local := Provider{Name: "local-mcp", URL: "http://127.0.0.1:8787/mcp", ReadOnly: true, Enabled: true}
	if err := local.Validate(); err != nil {
		t.Fatalf("expected loopback http allowed, got %v", err)
	}

	// Non-loopback HTTP is rejected.
	insecure := Provider{Name: "plain", URL: "http://mcp.example.com/mcp"}
	if err := insecure.Validate(); err == nil {
		t.Fatal("expected non-loopback http to fail validation")
	}

	// Embedded credentials in URL are rejected.
	creds := Provider{Name: "creds", URL: "https://user:pass@mcp.example.com/mcp"}
	if err := creds.Validate(); err == nil {
		t.Fatal("expected embedded credentials in URL to fail validation")
	}

	// Invalid authSecretRef syntax is rejected.
	badRef := Provider{Name: "badref", URL: "https://mcp.example.com/mcp", AuthSecretRef: "bad secret value!"}
	if err := badRef.Validate(); err == nil {
		t.Fatal("expected invalid authSecretRef to fail validation")
	}
}

func TestResolve(t *testing.T) {
	resolved, err := Resolve([]Provider{
		{
			Name:        "zeta",
			URL:         "https://zeta.example.com/mcp",
			EgressHosts: []string{"zeta.example.com", "assets.example.com"},
			ReadOnly:    true,
			Enabled:     true,
		},
		{
			Name:     "disabled-one",
			URL:      "http://not-allowed.example.com/mcp",
			ReadOnly: true,
			Enabled:  false,
		},
		{
			Name:          "alpha",
			URL:           "https://alpha.example.com/mcp",
			AllowedTools:  []string{"read_item"},
			AuthSecretRef: "ALPHA_SECRET",
			ReadOnly:      true,
			Enabled:       true,
		},
	})
	if err != nil {
		t.Fatalf("resolve failed: %v", err)
	}
	if len(resolved.Providers) != 2 {
		t.Fatalf("expected 2 enabled providers, got %d", len(resolved.Providers))
	}
	if resolved.Providers[0].Name != "alpha" || resolved.Providers[1].Name != "zeta" {
		t.Fatalf("expected sorted providers, got %+v", resolved.Providers)
	}
	if len(resolved.EgressHosts) != 3 {
		t.Fatalf("expected 3 deduplicated egress hosts, got %v", resolved.EgressHosts)
	}
}
