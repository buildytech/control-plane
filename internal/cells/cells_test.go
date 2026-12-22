package cells

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/buildytech/control-plane/internal/edition"
)

func TestGatewayKeyRoundTrip(t *testing.T) {
	sec := []byte("0123456789abcdef0123456789abcdef")
	for _, id := range []string{"abc123", "x_y", "k9txklsi4vpyocla"} {
		k := GatewayKey(sec, id)
		got, ok := CellOfKey(sec, k)
		if !ok || got != id {
			t.Fatalf("%s: %q %v", id, got, ok)
		}
		if _, ok := CellOfKey([]byte("other-secret-other-secret-other!!"), k); ok {
			t.Fatal("a key of another secret was accepted")
		}
		if _, ok := CellOfKey(sec, k[:len(k)-1]+"0"); ok && !strings.HasSuffix(k, "0") {
			t.Fatal("a forged key was accepted")
		}
	}
}

func TestContourPointsAtGateway(t *testing.T) {
	ed, err := edition.Load("../../examples/saas-ru.edition.json")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := Contour(ed, "http://127.0.0.1:8090/gw", "/usr/bin/node", "/opt/pi")
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Runtime string `json:"runtime"`
		OpenAI  []struct {
			BaseURL, KeyEnv string
			Models          []map[string]any
		} `json:"openai"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	if c.Runtime != "pi" || len(c.OpenAI) != 1 || c.OpenAI[0].BaseURL != "http://127.0.0.1:8090/gw/cloudru/v1" || c.OpenAI[0].KeyEnv != "FACTORY_GW_KEY" {
		t.Fatalf("%s", raw)
	}
	if strings.Contains(string(raw), "price") || strings.Contains(string(raw), "foundation-models") {
		t.Fatalf("the cell must not see prices or the provider's address: %s", raw)
	}
}

func TestParseTokenOutput(t *testing.T) {
	out := "id=tok_abc123 label=control-plane scopes=*\ntoken=fac_secret_token_value\n"
	tok, err := ParseTokenOutput(out)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if tok != "fac_secret_token_value" {
		t.Fatalf("got %q, want fac_secret_token_value", tok)
	}
	if _, err := ParseTokenOutput("id=tok_abc123 label=cli scopes=*\n"); err == nil {
		t.Fatal("expected error when token= line is missing")
	}
}

func TestClientV1Contract(t *testing.T) {
	const wantToken = "fac_test_token_123"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/host/hello":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"contract":"factory/v1","serverVersion":"0.1.0"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/workspaces":
			if got := r.Header.Get("Authorization"); got != "Bearer "+wantToken {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			var body struct {
				Name string `json:"name"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name == "" {
				http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"workspace":{"id":"ws_01","name":"` + body.Name + `","status":"ready"}}`))
		default:
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	cl := Client{Port: port, Token: wantToken, HTTP: srv.Client()}

	ctx := context.Background()
	if err := cl.Hello(ctx); err != nil {
		t.Fatalf("Hello: %v", err)
	}
	wsID, err := cl.CreateWorkspace(ctx, "demo")
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	if wsID != "ws_01" {
		t.Fatalf("got workspace id %q, want ws_01", wsID)
	}
}

func TestIncusDriverFactoryContract(t *testing.T) {
	var calls []string
	var gwEnv string
	drv := &Incus{
		Image:   "factory-cell",
		Profile: "factory",
		Run: func(_ context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
			cmd := name + " " + strings.Join(args, " ")
			calls = append(calls, cmd)
			if strings.Contains(cmd, "token new") {
				return []byte("id=tok_1 label=control-plane scopes=*\ntoken=fac_incus_tok\n"), nil
			}
			if strings.Contains(cmd, "/etc/factory/gateway.env") {
				gwEnv = string(stdin)
			}
			return nil, nil
		},
	}

	spec := Spec{
		ID:          "ws42",
		ContourJSON: []byte(`{"runtime":"pi"}`),
		GatewayKey:  "gw_ws42_secret",
	}
	info, err := drv.Create(context.Background(), spec)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if info.HostToken != "fac_incus_tok" {
		t.Fatalf("HostToken = %q, want fac_incus_tok", info.HostToken)
	}
	if info.PreviewPort != 0 {
		t.Fatalf("PreviewPort = %d, want 0", info.PreviewPort)
	}
	if err := drv.Start(context.Background(), spec, info); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if gwEnv != "FACTORY_GW_KEY=gw_ws42_secret\n" {
		t.Fatalf("gateway.env = %q", gwEnv)
	}
	joined := strings.Join(calls, "\n")
	for _, want := range []string{
		"incus launch factory-cell cell-ws42 --profile factory",
		"cell-ws42/var/lib/factory/contour.json",
		"sudo -u factory factory-server token new --data-dir /var/lib/factory --label control-plane",
		"connect=tcp:127.0.0.1:8787",
		"cell-ws42/etc/factory/gateway.env",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing expected incus call %q in:\n%s", want, joined)
		}
	}
}

func TestProcessDriverLifecycle(t *testing.T) {
	tmp := t.TempDir()
	stub := filepath.Join(tmp, "factory-server")
	script := `#!/bin/sh
set -eu
if [ "$1" = "token" ] && [ "$2" = "new" ]; then
  printf 'id=tok_stub label=control-plane scopes=*\ntoken=fac_stub_token\n'
  exit 0
fi
if [ "$1" = "serve" ]; then
  printf '%s\n' "$@" > "$FACTORY_DATA_DIR/serve.args"
  printf '%s\n' "$FACTORY_GW_KEY" > "$FACTORY_DATA_DIR/gw.key"
  sleep 30
  exit 0
fi
exit 2
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	drv := &Process{Root: filepath.Join(tmp, "cells"), Server: stub}
	spec := Spec{
		ID:          "cell1",
		ContourJSON: []byte(`{"runtime":"pi"}`),
		GatewayKey:  "gw_cell1_key",
	}
	info, err := drv.Create(context.Background(), spec)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if info.HostToken != "fac_stub_token" {
		t.Fatalf("HostToken = %q, want fac_stub_token", info.HostToken)
	}
	if err := drv.Start(context.Background(), spec, info); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = drv.Delete(context.Background(), spec.ID) }()
	if !drv.Running(spec.ID) {
		t.Fatal("expected cell to be running")
	}
	if err := drv.Stop(context.Background(), spec.ID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}
