package install

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/buildytech/control-plane/internal/edition"
)

const testKey = "test-cursor-key-not-real-0123456789"

type call struct {
	args  []string
	stdin string
	env   []string
}

func fakeServer(t *testing.T, fail string) (*[]call, func(string, []string, io.Reader, []string) (string, error)) {
	t.Helper()
	var calls []call
	return &calls, func(bin string, args []string, stdin io.Reader, env []string) (string, error) {
		c := call{args: args, env: env}
		if stdin != nil {
			b, _ := io.ReadAll(stdin)
			c.stdin = string(b)
		}
		calls = append(calls, c)
		if fail != "" && args[0] == fail {
			return "set-key: refused " + c.stdin, errors.New("exit status 1")
		}
		return "", nil
	}
}

func privateOpts(t *testing.T, run func(string, []string, io.Reader, []string) (string, error), env map[string]string) (PrivateOptions, *bytes.Buffer, string) {
	t.Helper()
	ed, err := edition.Load("../../examples/private-browser.edition.json")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	var out bytes.Buffer
	return PrivateOptions{Edition: ed, EditionFile: "/e/edition.json", Prefix: dir, DataDir: "/var/lib/vc", Apply: true, Out: &out, Run: run,
		LookPath: func(n string) (string, error) { return filepath.Join(dir, "usr", "bin", n), nil },
		Getenv:   func(k string) string { return env[k] }}, &out, filepath.Join(dir, "vibechat-server.env")
}

func TestDeliverCursorKeyMovesItOutOfTheEnvFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "s.env")
	if err := os.WriteFile(f, []byte("# c\nVIBECHAT_X_KEY=abc\nCURSOR_API_KEY="+testKey+"\nOTHER=1\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	var got string
	ok, err := DeliverCursorKey("CURSOR_API_KEY", f, nil, func(k string) error { got = k; return nil })
	if err != nil || !ok || got != testKey {
		t.Fatalf("%v %v", ok, err)
	}
	raw, _ := os.ReadFile(f)
	if strings.Contains(string(raw), testKey) || string(raw) != "# c\nVIBECHAT_X_KEY=abc\nCURSOR_API_KEY=\nOTHER=1\n" {
		t.Fatalf("%q", raw)
	}
	if st, _ := os.Stat(f); st.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v", st.Mode())
	}
	// nothing left to deliver the second time
	if ok, err := DeliverCursorKey("CURSOR_API_KEY", f, nil, func(string) error { t.Fatal("stored twice"); return nil }); ok || err != nil {
		t.Fatalf("%v %v", ok, err)
	}
	// quotes are stripped; a store failure leaves the file alone
	if err := os.WriteFile(f, []byte(`CURSOR_API_KEY="`+testKey+`"`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := DeliverCursorKey("CURSOR_API_KEY", f, nil, func(k string) error {
		if k != testKey {
			t.Fatalf("key %q", k)
		}
		return errors.New("no")
	}); err == nil {
		t.Fatal("a failed store must fail")
	}
	if raw, _ := os.ReadFile(f); !strings.Contains(string(raw), testKey) {
		t.Fatal("the key must stay in the file when it was not stored")
	}
}

func TestPrivateApplyStoresTheKeyAndNeverPrintsIt(t *testing.T) {
	calls, run := fakeServer(t, "")
	o, out, envFile := privateOpts(t, run, nil)
	if err := os.WriteFile(envFile, []byte("CURSOR_API_KEY="+testKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Private(o); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 2 || strings.Join((*calls)[0].args, " ") != "edition apply /e/edition.json" || (*calls)[1].args[0] != "set-key" {
		t.Fatalf("%+v", *calls)
	}
	if (*calls)[1].stdin != testKey+"\n" {
		t.Fatal("the key must go over stdin")
	}
	for _, c := range *calls {
		if strings.Contains(strings.Join(c.args, " "), testKey) || strings.Contains(strings.Join(c.env, " "), testKey) {
			t.Fatal("the key is in argv or the environment of the child")
		}
		if len(c.env) != 1 || c.env[0] != "VIBECHAT_DATA_DIR=/var/lib/vc" {
			t.Fatalf("env %v", c.env)
		}
	}
	if strings.Contains(out.String(), testKey) {
		t.Fatal("the key was printed")
	}
	if raw, _ := os.ReadFile(envFile); strings.Contains(string(raw), testKey) {
		t.Fatal("the env file still holds the key")
	}
	if !strings.Contains(out.String(), "no longer carries it") || !strings.Contains(out.String(), "WARNING: cursor-sdk-bridge is not next to vibechat-server") {
		t.Fatal(out.String())
	}
}

func TestPrivateApplyTakesTheKeyFromTheJobEnvironmentAndWritesTheTemplate(t *testing.T) {
	calls, run := fakeServer(t, "")
	o, out, envFile := privateOpts(t, run, map[string]string{"CURSOR_API_KEY": testKey})
	bridge := t.TempDir()
	if err := os.WriteFile(filepath.Join(bridge, "manifest.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	g := o.Getenv
	o.Getenv = func(k string) string {
		if k == "VIBECHAT_BRIDGE_DIR" {
			return bridge
		}
		return g(k)
	}
	if err := Private(o); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 2 || (*calls)[1].stdin != testKey+"\n" {
		t.Fatalf("%+v", *calls)
	}
	raw, err := os.ReadFile(envFile)
	if err != nil || strings.Contains(string(raw), testKey) || !strings.Contains(string(raw), "CURSOR_API_KEY=\n") {
		t.Fatalf("%v %q", err, raw)
	}
	if st, _ := os.Stat(envFile); st.Mode().Perm() != 0o600 {
		t.Fatal("env file must be 0600")
	}
	if strings.Contains(out.String(), testKey) || !strings.Contains(out.String(), "cursor-sdk-bridge found") {
		t.Fatal(out.String())
	}
}

func TestPrivateApplyFailureNeverEchoesTheKey(t *testing.T) {
	_, run := fakeServer(t, "set-key")
	o, out, envFile := privateOpts(t, run, nil)
	if err := os.WriteFile(envFile, []byte("CURSOR_API_KEY="+testKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := Private(o)
	if err == nil || strings.Contains(err.Error(), testKey) || strings.Contains(out.String(), testKey) {
		t.Fatalf("%v", err)
	}
	if raw, _ := os.ReadFile(envFile); !strings.Contains(string(raw), testKey) {
		t.Fatal("the key must stay in the file when it was not stored")
	}
}

func TestPrivateWithoutApplyPrintsTheSteps(t *testing.T) {
	var out bytes.Buffer
	if err := Main([]string{"--edition", "../../examples/private-browser.edition.json", "--prefix", t.TempDir()}, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"vibechat-server edition apply", "--apply", "never reads CURSOR_API_KEY from its environment", "ships in the vibechat-server package"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q in %s", want, out.String())
		}
	}
}

func TestBridgeBesideFindsThePackageLayout(t *testing.T) {
	root := t.TempDir()
	lib := filepath.Join(root, "usr", "lib", "vibechat-server")
	if err := os.MkdirAll(filepath.Join(lib, "bridge"), 0o755); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(lib, "vibechat-server")
	_ = os.WriteFile(exe, []byte("x"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "usr", "bin"), 0o755)
	if err := os.Symlink(exe, filepath.Join(root, "usr", "bin", "vibechat-server")); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "usr", "bin", "vibechat-server")
	if BridgeBeside(link, nil) != "" {
		t.Fatal("no manifest yet")
	}
	_ = os.WriteFile(filepath.Join(lib, "bridge", "manifest.json"), []byte("{}"), 0o644)
	if BridgeBeside(link, nil) == "" {
		t.Fatal("the bridge next to the real binary must be found through the symlink")
	}
}

func TestPrivateRunAsRunsTheServerThroughRunuser(t *testing.T) {
	var seen [][]string
	run := func(bin string, args []string, stdin io.Reader, env []string) (string, error) {
		seen = append(seen, append([]string{bin}, args...))
		if len(env) != 0 {
			t.Fatalf("the environment must be set inside runuser: %v", env)
		}
		return "", nil
	}
	o, _, envFile := privateOpts(t, run, nil)
	o.RunAs = "vibechat"
	if err := os.WriteFile(envFile, []byte("CURSOR_API_KEY="+testKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Private(o); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || !strings.HasPrefix(strings.Join(seen[0], " "), "runuser -u vibechat -- env VIBECHAT_DATA_DIR=/var/lib/vc ") || !strings.HasSuffix(strings.Join(seen[1], " "), " set-key") {
		t.Fatalf("%v", seen)
	}
	if strings.Contains(strings.Join(seen[1], " "), testKey) {
		t.Fatal("key in argv")
	}
}
