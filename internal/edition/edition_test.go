package edition

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestVendoredSchemaMatchesPin(t *testing.T) {
	src, raw := SchemaSource()
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != src.SHA256 {
		t.Fatalf("schema/edition.schema.json sha256 %s, SOURCE.json pins %s: run scripts/sync-schema.sh", got, src.SHA256)
	}
	if src.Repo != "buildytech/configurator" || len(src.Commit) != 40 {
		t.Fatalf("bad SOURCE.json: %+v", src)
	}
}

func TestExamplesAreValid(t *testing.T) {
	files, _ := filepath.Glob("../../examples/*.edition.json")
	if len(files) < 3 {
		t.Fatalf("want the example editions, got %v", files)
	}
	for _, f := range files {
		if _, err := Load(f); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}

func TestFailClosed(t *testing.T) {
	raw, err := os.ReadFile("../../examples/saas-ru.edition.json")
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(m map[string]any){
		"cursor in saas":       func(m map[string]any) { m["runtimes"] = []any{"pi", "cursor-sdk"} },
		"non-RU provider":      func(m map[string]any) { m["providers"].([]any)[0].(map[string]any)["jurisdiction"] = "global" },
		"secret field":         func(m map[string]any) { m["apiKey"] = "x" },
		"unknown profile":      func(m map[string]any) { m["profile"] = "saas-world" },
		"eu region in RU":      func(m map[string]any) { m["dataRegion"] = "eu" },
		"robokassa in RU saas": func(m map[string]any) { m["billing"].(map[string]any)["gateway"] = "robokassa" },
		"no auth in saas":      func(m map[string]any) { delete(m, "auth") },
	}
	for name, mutate := range cases {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		mutate(m)
		doc, _ := json.Marshal(m)
		if _, err := Parse(doc); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
