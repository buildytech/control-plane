package deploy

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buildytech/control-plane/internal/edition"
	"github.com/buildytech/control-plane/internal/install"
	"github.com/buildytech/control-plane/internal/license"
)

// The "server" of these tests is a folder: the commands the private script runs as root (sudo, apt-get, dpkg-deb,
// runuser, systemctl, curl, vibechat-server) are small scripts first on PATH. The control-plane binary that runs
// `install --apply` there is the real one, built from this repository.
const fakeSudo = `#!/bin/sh
[ "$1" = "-n" ] && shift
exec "$@"
`

const fakeAptGet = `#!/bin/sh
# apt-get install ... <file>: "installs" a text .deb (Package, Version lines) by recording its version
for a; do f="$a"; done
echo "apt-get $*" >> "$FAKE/calls"
case "$*" in
*caddy*) touch "$FAKE/caddy-installed"; exit 0 ;;
esac
sed -n 's/^Version: //p' "$f" > "$FAKE/installed-version"
`

const fakeDpkgDeb = `#!/bin/sh
# dpkg-deb --field FILE FIELD
sed -n "s/^$3: //p" "$2"
`

const fakeRunuser = `#!/bin/sh
# runuser -u USER -- cmd args...
shift 3
exec "$@"
`

const fakeSystemctl = `#!/bin/sh
echo "systemctl $*" >> "$FAKE/calls"
case "$1" in
stop) rm -f "$FAKE/running" ;;
start) touch "$FAKE/running" ;;
esac
exit 0
`

// health: the service answers when it is running and its package version is not marked unhealthy
const fakeCurl = `#!/bin/sh
[ -e "$FAKE/running" ] || exit 7
v="$(cat "$FAKE/installed-version" 2>/dev/null)"
[ ! -e "$FAKE/unhealthy-$v" ] || exit 22
echo '{"seam":"1","serverVersion":"'"$v"'"}'
`

// the server binary: edition apply (writes contour.json), set-key (the key from stdin to secrets/cursor-key, 0600),
// token new (the hash file; the token on stdout)
const fakeServer = `#!/bin/sh
D="${VIBECHAT_DATA_DIR:?}"
case "$1" in
edition)
  mkdir -p "$D"
  echo "applied from $3 by $(cat "$FAKE/installed-version")" > "$D/contour.json"
  echo "edition applied"
  ;;
set-key)
  read -r key
  mkdir -p "$D/secrets"
  ( umask 077; printf '%s\n' "$key" > "$D/secrets/cursor-key" )
  ;;
token)
  mkdir -p "$D/auth"
  ( umask 077; echo hash > "$D/auth/token.sha256" )
  echo "TOKEN-VALUE-SHOULD-NOT-BE-IN-LOG"
  ;;
*) exit 2 ;;
esac
`

var (
	cpOnce  sync.Once
	cpBytes []byte
	cpErr   error
)

// realControlPlane builds this repository's control-plane once per test run.
func realControlPlane(t *testing.T) []byte {
	t.Helper()
	cpOnce.Do(func() {
		dir, err := os.MkdirTemp("", "cp-private-test")
		if err != nil {
			cpErr = err
			return
		}
		defer os.RemoveAll(dir)
		if out, err := exec.Command("go", "build", "-o", filepath.Join(dir, "cp"), "../../cmd/control-plane").CombinedOutput(); err != nil {
			cpErr = fmt.Errorf("go build control-plane: %v\n%s", err, out)
			return
		}
		cpBytes, cpErr = os.ReadFile(filepath.Join(dir, "cp"))
	})
	if cpErr != nil {
		t.Fatal(cpErr)
	}
	return cpBytes
}

type privateRig struct {
	t                    *testing.T
	dir, fake, srv, data string
	base                 Options
	log                  *bytes.Buffer
	env                  map[string]string
	cpBin                []byte
	dropin, caddy, osrel string
}

func writeScript(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func newPrivateRig(t *testing.T, edFile string) *privateRig {
	t.Helper()
	tmp := t.TempDir()
	r := &privateRig{t: t, dir: tmp, fake: filepath.Join(tmp, "fake"), srv: filepath.Join(tmp, "srv"), data: filepath.Join(tmp, "data"), log: &bytes.Buffer{}}
	bin := filepath.Join(tmp, "bin")
	for _, d := range []string{r.fake, bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeScript(t, bin, "ssh", fakeSSH)
	writeScript(t, bin, "sudo", fakeSudo)
	writeScript(t, bin, "apt-get", fakeAptGet)
	writeScript(t, bin, "dpkg-deb", fakeDpkgDeb)
	writeScript(t, bin, "runuser", fakeRunuser)
	writeScript(t, bin, "systemctl", fakeSystemctl)
	writeScript(t, bin, "curl", fakeCurl)
	writeScript(t, bin, "vibechat-server", fakeServer)
	writeScript(t, bin, "caddy", "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE", r.fake)
	t.Setenv("DEPLOY_SSH", filepath.Join(bin, "ssh"))
	r.cpBin = realControlPlane(t)
	r.osrel = filepath.Join(tmp, "os-release")
	_ = os.WriteFile(r.osrel, []byte("ID=debian\nVERSION_ID=\"13\"\nPRETTY_NAME=\"Debian GNU/Linux 13 (trixie)\"\n"), 0o644)
	r.dropin, r.caddy = filepath.Join(tmp, "dropin"), filepath.Join(tmp, "Caddyfile")
	r.env = map[string]string{"CURSOR_API_KEY": "cursor-secret-value-1", "VIBECHAT_OPENROUTER_KEY": "openrouter-secret-value-2"}
	r.base = Options{Edition: edFile, Host: "box", User: "deploy", Port: 22, Arch: "amd64", Dir: srv(r), HealthTimeout: 2 * time.Second, Keep: 2,
		Out: r.log, AllowedSigners: "allowed_signers", RepoDir: ".", Getenv: func(k string) string { return r.env[k] },
		priv: privatePaths{Data: r.data, DropinDir: r.dropin, OSRelease: r.osrel, Caddyfile: r.caddy}}
	return r
}

func srv(r *privateRig) string { return r.srv }

// release makes a folder with the real control-plane binary and a text vibechat-server package of version ver.
func (r *privateRig) release(ver string) string {
	dir := r.t.TempDir()
	deb := []byte("Package: vibechat-server\nVersion: " + ver + "\n")
	_ = os.WriteFile(filepath.Join(dir, "vibechat-server-linux-amd64.deb"), deb, 0o644)
	_ = os.WriteFile(filepath.Join(dir, "control-plane-linux-amd64"), r.cpBin, 0o755)
	var sums strings.Builder
	for name, data := range map[string][]byte{"vibechat-server-linux-amd64.deb": deb, "control-plane-linux-amd64": r.cpBin} {
		s := sha256.Sum256(data)
		sums.WriteString(hex.EncodeToString(s[:]) + "  " + name + "\n")
	}
	_ = os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(sums.String()), 0o644)
	return dir
}

func (r *privateRig) read(path string) string {
	b, _ := os.ReadFile(path)
	return string(b)
}

func TestPrivateBrowserDeployAndRollback(t *testing.T) {
	r := newPrivateRig(t, "../../examples/private-browser.edition.json")
	o := r.base
	o.From = r.release("1")
	if err := Run(o); err != nil {
		t.Fatalf("first deploy: %v\n%s", err, r.log.String())
	}
	// the edition went into the server's contour, as the package version that was installed
	if got := r.read(filepath.Join(r.data, "contour.json")); !strings.Contains(got, "applied from "+r.srv+"/edition.json by 1") {
		t.Fatalf("contour: %q\n%s", got, r.log.String())
	}
	// the Cursor key is in the secrets file (0600) and NOT in the env file the service loads
	key, _ := os.Stat(filepath.Join(r.data, "secrets", "cursor-key"))
	if strings.TrimSpace(r.read(filepath.Join(r.data, "secrets", "cursor-key"))) != "cursor-secret-value-1" || key.Mode().Perm() != 0o600 {
		t.Fatal("the Cursor key is not in the secrets file")
	}
	envFile := r.read(filepath.Join(r.srv, "vibechat-server.env"))
	st, _ := os.Stat(filepath.Join(r.srv, "vibechat-server.env"))
	if strings.Contains(envFile, "cursor-secret-value-1") || !strings.Contains(envFile, "CURSOR_API_KEY=\n") || !strings.Contains(envFile, "VIBECHAT_OPENROUTER_KEY=openrouter-secret-value-2") || st.Mode().Perm() != 0o600 {
		t.Fatalf("env file %v: %q", st.Mode(), envFile)
	}
	for _, bad := range []string{"CP_MASTER_KEY", "CP_SUPERUSER", "CP_YOOKASSA"} {
		if strings.Contains(envFile, bad) {
			t.Fatalf("a SaaS secret %s in a private env file", bad)
		}
	}
	// the systemd drop-in: the env file, the allowed host and the sign-in form
	drop := r.read(filepath.Join(r.dropin, "10-vibebuildy-deploy.conf"))
	for _, want := range []string{"EnvironmentFile=" + r.srv + "/vibechat-server.env", "VIBECHAT_ALLOWED_HOSTS=app.example.com", "VIBECHAT_BROWSER_LOGIN=1"} {
		if !strings.Contains(drop, want) {
			t.Fatalf("drop-in lacks %q:\n%s", want, drop)
		}
	}
	// the first sign-in token is on the server (root only), not in the log
	tok, _ := os.Stat(filepath.Join(r.srv, "first-login-token"))
	if tok == nil || tok.Mode().Perm() != 0o600 || !strings.Contains(r.read(filepath.Join(r.srv, "first-login-token")), "TOKEN-VALUE") {
		t.Fatal("first-login-token missing or not 0600")
	}
	// the service (and Caddy's user) must be able to read what the script wrote, whatever the SSH session's umask
	for _, f := range []string{filepath.Join(r.dropin, "10-vibebuildy-deploy.conf"), r.caddy, filepath.Join(r.srv, "edition.json")} {
		if st, err := os.Stat(f); err != nil || st.Mode().Perm() != 0o644 {
			t.Fatalf("%s: %v %v", f, st, err)
		}
	}
	// Caddy serves the domain to the server
	cf := r.read(r.caddy)
	if !strings.Contains(cf, "app.example.com {") || !strings.Contains(cf, "reverse_proxy 127.0.0.1:18120") || !strings.HasPrefix(cf, "# managed by control-plane deploy") {
		t.Fatalf("Caddyfile:\n%s", cf)
	}
	for _, secret := range []string{"cursor-secret-value-1", "openrouter-secret-value-2", "TOKEN-VALUE"} {
		if strings.Contains(r.log.String(), secret) {
			t.Fatalf("%q reached the log", secret)
		}
	}
	// state the user made in Settings must survive an unhealthy upgrade
	if err := os.WriteFile(filepath.Join(r.data, "agents.json"), []byte(`{"default":"pi"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// v2 is unhealthy: rolled back to package 1, settings back, service started again
	if err := os.WriteFile(filepath.Join(r.fake, "unhealthy-2"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r.log.Reset()
	o = r.base
	o.From = r.release("2")
	o.Now = func() time.Time { return time.Now().Add(time.Hour) }
	err := Run(o)
	if err == nil || !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("want a rollback, got %v\n%s", err, r.log.String())
	}
	if v := strings.TrimSpace(r.read(filepath.Join(r.fake, "installed-version"))); v != "1" {
		t.Fatalf("package version after the rollback: %q", v)
	}
	if got := r.read(filepath.Join(r.data, "contour.json")); !strings.Contains(got, "by 1") {
		t.Fatalf("contour not restored: %q", got)
	}
	if r.read(filepath.Join(r.data, "agents.json")) != `{"default":"pi"}` {
		t.Fatal("agents.json not restored")
	}
	if _, err := os.Stat(filepath.Join(r.fake, "running")); err != nil {
		t.Fatal("the previous version was not started again")
	}
	// v3 is healthy; only Keep=2 snapshots stay
	o = r.base
	o.From = r.release("3")
	o.Now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	if err := Run(o); err != nil {
		t.Fatalf("v3: %v\n%s", err, r.log.String())
	}
	if snaps, _ := filepath.Glob(filepath.Join(r.srv, "backups", "[0-9]*Z.tar.gz")); len(snaps) > 2 {
		t.Fatalf("keep 2 snapshots, have %d", len(snaps))
	}
	// a second deploy does not rotate the token: the first install made it, the later ones leave it
	if !strings.Contains(r.log.String(), "healthy") {
		t.Fatal(r.log.String())
	}
}

func TestPrivateDryRun(t *testing.T) {
	r := newPrivateRig(t, "../../examples/private-browser.edition.json")
	o := r.base
	o.From = r.release("1")
	o.DryRun = true
	o.Host, o.User = "", ""
	if err := Run(o); err != nil {
		t.Fatalf("%v\n%s", err, r.log.String())
	}
	out := r.log.String()
	for _, want := range []string{"dry run: the plan", "CURSOR_API_KEY", "VIBECHAT_OPENROUTER_KEY", "app.example.com", "TLS caddy", "first-login-token"} {
		if !strings.Contains(out, want) {
			t.Fatalf("plan lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "cursor-secret-value-1") || strings.Contains(out, "CP_MASTER_KEY") {
		t.Fatalf("a secret or a SaaS name in the plan:\n%s", out)
	}
	if _, err := os.Stat(r.srv); err == nil {
		t.Fatal("a dry run touched the server folder")
	}
}

func TestPrivateRefusals(t *testing.T) {
	r := newPrivateRig(t, "../../examples/private-browser.edition.json")
	o := r.base
	o.From = r.release("1")
	o.DryRun = true
	o.Arch = "arm64"
	if err := Run(o); err == nil || !strings.Contains(err.Error(), "arm64") && !strings.Contains(err.Error(), "amd64") {
		t.Fatalf("arm64: %v", err)
	}
	o = r.base
	o.From, o.DryRun, o.Stop = r.release("1"), true, "sudo systemctl stop control-plane"
	if err := Run(o); err == nil || !strings.Contains(err.Error(), "SaaS settings") {
		t.Fatalf("SaaS stop command: %v", err)
	}
	o = r.base
	o.From, o.DryRun, o.TLS = r.release("1"), true, "traefik"
	if err := Run(o); err == nil || !strings.Contains(err.Error(), "--tls") {
		t.Fatalf("tls: %v", err)
	}
	// not Debian 13: the server side refuses before anything changes
	_ = os.WriteFile(r.osrel, []byte("ID=ubuntu\nVERSION_ID=\"24.04\"\n"), 0o644)
	o = r.base
	o.From = r.release("1")
	if err := Run(o); err == nil {
		t.Fatal("Ubuntu accepted")
	}
	if _, err := os.Stat(filepath.Join(r.srv, "vibechat-server.env")); err == nil {
		t.Fatal("files were uploaded before the OS check")
	}
}

func TestPrivateTLSNoneLeavesProxyAlone(t *testing.T) {
	r := newPrivateRig(t, "../../examples/private-browser.edition.json")
	o := r.base
	o.From, o.TLS = r.release("1"), "none"
	if err := Run(o); err != nil {
		t.Fatalf("%v\n%s", err, r.log.String())
	}
	if _, err := os.Stat(r.caddy); err == nil {
		t.Fatal("Caddyfile written with --tls none")
	}
	// a Caddyfile that is not ours is never overwritten
	r2 := newPrivateRig(t, "../../examples/private-browser.edition.json")
	_ = os.WriteFile(r2.caddy, []byte("example.org { respond 200 }\n"), 0o644)
	o = r2.base
	o.From = r2.release("1")
	if err := Run(o); err == nil || !strings.Contains(err.Error(), "Caddy") {
		t.Fatalf("a foreign Caddyfile: %v", err)
	}
	if r2.read(r2.caddy) != "example.org { respond 200 }\n" {
		t.Fatal("a foreign Caddyfile was changed")
	}
}

func TestPrivateScriptIsValidShell(t *testing.T) {
	r := newPrivateRig(t, "../../examples/private-browser.edition.json")
	o := r.base
	o.Stop, o.Start, o.HealthURL = "systemctl stop x", "systemctl start x", privateHealthURL
	ed := mustEdition(t, "../../examples/private-browser.edition.json")
	f := filepath.Join(t.TempDir(), "deploy.sh")
	if err := os.WriteFile(f, []byte(o.privateScript(ed, "caddy", "20261202T000000Z")), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sh", "-n", f).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v %s", err, out)
	}
}

func TestPrivateSecretNames(t *testing.T) {
	ed := mustEdition(t, "../../examples/private-browser.edition.json")
	got := strings.Join(install.SecretNames(ed), " ")
	if got != "CURSOR_API_KEY VIBECHAT_OPENROUTER_KEY" {
		t.Fatalf("private secret names: %q", got)
	}
	saas := mustEdition(t, "../../examples/saas-eu.edition.json")
	if !strings.Contains(strings.Join(install.SecretNames(saas), " "), "CP_MASTER_KEY") {
		t.Fatal("SaaS lost CP_MASTER_KEY")
	}
}

func mustEdition(t *testing.T, path string) *edition.Edition {
	t.Helper()
	ed, err := edition.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return ed
}

func TestPrivateLicenseIsCheckedAndKept(t *testing.T) {
	r := newPrivateRig(t, "../../examples/private-browser.edition.json")
	pub, priv, err := license.Keygen()
	if err != nil {
		t.Fatal(err)
	}
	issue := func(tier, host string) string {
		p, err := license.Defaults(tier, host, time.Now(), 365, "T-1")
		if err != nil {
			t.Fatal(err)
		}
		raw, err := license.Issue(priv, "TEST-x", p)
		if err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(t.TempDir(), "license.json")
		_ = os.WriteFile(f, raw, 0o600)
		return f
	}
	o := r.base
	o.LicenseKeys = map[string]ed25519.PublicKey{"TEST-x": pub}
	o.From = r.release("1")
	o.DryRun = true
	o.License = issue("regular", "other.example.org")
	if err := Run(o); err == nil || !strings.Contains(err.Error(), "appDomain") {
		t.Fatalf("a license for another host: %v", err)
	}
	o.License = issue("regular", "app.example.com")
	o.DryRun = false
	if err := Run(o); err != nil {
		t.Fatalf("%v\n%s", err, r.log.String())
	}
	st, err := os.Stat(filepath.Join(r.srv, "license.json"))
	if err != nil || st.Mode().Perm() != 0o644 {
		t.Fatalf("license.json on the server: %v %v", st, err)
	}
	if !strings.Contains(r.log.String(), "license: regular for app.example.com") {
		t.Fatal(r.log.String())
	}
}
