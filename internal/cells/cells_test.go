package cells

import (
	"encoding/json"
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
	if c.Runtime != "pi" || len(c.OpenAI) != 1 || c.OpenAI[0].BaseURL != "http://127.0.0.1:8090/gw/cloudru/v1" || c.OpenAI[0].KeyEnv != "VIBECHAT_GW_KEY" {
		t.Fatalf("%s", raw)
	}
	if strings.Contains(string(raw), "price") || strings.Contains(string(raw), "foundation-models") {
		t.Fatalf("the cell must not see prices or the provider's address: %s", raw)
	}
}
