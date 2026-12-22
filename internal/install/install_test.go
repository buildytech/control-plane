package install

import (
	"bytes"
	"github.com/buildytech/control-plane/internal/edition"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallLayout(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer
	if err := Main([]string{"--edition", "../../examples/saas-ru.edition.json", "--prefix", dir, "--driver", "process"}, &out); err != nil {
		t.Fatal(err)
	}
	env, err := os.ReadFile(filepath.Join(dir, "control-plane.env"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"VIBECHAT_CLOUDRU_KEY=\n", "CP_YOOKASSA_SHOP_ID=\n", "CP_DRIVER=process", "CP_SERVER_BIN=/usr/local/bin/factory-server"} {
		if !strings.Contains(string(env), want) {
			t.Errorf("env file lacks %q", want)
		}
	}
	if st, _ := os.Stat(filepath.Join(dir, "control-plane.env")); st.Mode().Perm() != 0o600 {
		t.Error("env file must be 0600")
	}
	if _, err := os.Stat(filepath.Join(dir, "control-plane.service")); err != nil {
		t.Error(err)
	}
	// a second run never overwrites the operator's env file
	if err := Main([]string{"--edition", "../../examples/saas-ru.edition.json", "--prefix", dir, "--driver", "process"}, &out); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "control-plane.env.new")); err != nil {
		t.Error("expected control-plane.env.new")
	}
}

func TestInstallPrivateEdition(t *testing.T) {
	var out bytes.Buffer
	if err := Main([]string{"--edition", "../../examples/private-browser.edition.json", "--prefix", t.TempDir()}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "vibechat-server edition apply") {
		t.Fatal(out.String())
	}
}

func TestInstallRejectsBadEdition(t *testing.T) {
	f := filepath.Join(t.TempDir(), "e.json")
	_ = os.WriteFile(f, []byte(`{"schemaVersion":1}`), 0o600)
	if err := Main([]string{"--edition", f, "--prefix", t.TempDir()}, &bytes.Buffer{}); err == nil {
		t.Fatal("accepted a bad edition")
	}
}

func TestSecretNamesIncludesCursorKey(t *testing.T) {
	ed, err := editionLoad()
	if err != nil {
		t.Fatal(err)
	}
	names := SecretNames(ed)
	for _, n := range names {
		if n == "CURSOR_API_KEY" {
			t.Fatalf("saas example must not include the Cursor key, got %v", names)
		}
	}
	priv, err := edition.Load("../../examples/private-browser.edition.json")
	if err != nil {
		t.Fatal(err)
	}
	names = SecretNames(priv)
	found := false
	for _, n := range names {
		if n == "CURSOR_API_KEY" {
			found = true
		}
	}
	if !found {
		t.Fatalf("private edition with cursor-sdk: SecretNames=%v", names)
	}
}

func editionLoad() (*edition.Edition, error) {
	return edition.Load("../../examples/saas-ru.edition.json")
}
