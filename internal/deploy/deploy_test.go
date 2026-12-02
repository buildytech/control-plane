package deploy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestVerifySum(t *testing.T) {
	data := []byte("binary")
	s := sha256.Sum256(data)
	sums := []byte(hex.EncodeToString(s[:]) + "  control-plane-linux-amd64\n")
	if err := VerifySum(sums, "control-plane-linux-amd64", data); err != nil {
		t.Fatal(err)
	}
	if err := VerifySum(sums, "control-plane-linux-amd64", []byte("tampered")); err == nil {
		t.Fatal("tampered binary accepted")
	}
	if err := VerifySum(sums, "control-plane-linux-arm64", data); err == nil {
		t.Fatal("missing line accepted")
	}
}

func TestVersions(t *testing.T) {
	if !Newer("v0.2.0", "v0.1.9") || Newer("v0.1.0", "v0.1.0") || !Newer("v0.2.0", "v0.2.0-rc.1") || Newer("v0.2.0-rc.1", "v0.2.0") || !Newer("v1.0.0", "v0.99.99") {
		t.Fatal("semver order")
	}
	rs := []Release{{Tag: "v0.1.0"}, {Tag: "v0.3.0-rc.1", Prerelease: true}, {Tag: "v0.2.0"}, {Tag: "v9.9.9", Draft: true}}
	if r, _ := LatestIn(rs, "stable"); r.Tag != "v0.2.0" {
		t.Fatalf("stable: %s", r.Tag)
	}
	if r, _ := LatestIn(rs, "edge"); r.Tag != "v0.3.0-rc.1" {
		t.Fatalf("edge: %s", r.Tag)
	}
}

func TestScriptIsValidShell(t *testing.T) {
	o := Options{Dir: "/opt/it's", Stop: "sudo systemctl stop control-plane", Start: "sudo systemctl start control-plane", HealthURL: "http://127.0.0.1:8090/_cp/healthz", HealthTimeout: time.Minute, AgeIdentity: "/etc/vibebuildy/age.key", Keep: 5}
	f := filepath.Join(t.TempDir(), "deploy.sh")
	if err := os.WriteFile(f, []byte(o.script("20261202T000000Z")), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sh", "-n", f).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v %s", err, out)
	}
}

const fakeSSH = `#!/bin/sh
# test double of ssh: skip the options, run the remote command locally
while [ $# -gt 1 ]; do
  case "$1" in -p|-o|-i) shift 2 ;; *) shift ;; esac
done
exec sh -c "$1"
`

// fakeBinary stands in for control-plane on the "server": health passes unless $D/unhealthy-<version> exists.
func fakeBinary(ver string) string {
	return `#!/bin/sh
D="$(cd "$(dirname "$0")/.." && pwd)"
case "$1" in
version) echo "control-plane ` + ver + `" ;;
edition) exit 0 ;;
health) [ ! -e "$D/unhealthy-` + ver + `" ] || { echo "not healthy" >&2; exit 1; }; echo '{"ok":true}' ;;
esac
`
}

func release(t *testing.T, ver string) string {
	t.Helper()
	dir := t.TempDir()
	bin := []byte(fakeBinary(ver))
	if err := os.WriteFile(filepath.Join(dir, "control-plane-linux-amd64"), bin, 0o755); err != nil {
		t.Fatal(err)
	}
	s := sha256.Sum256(bin)
	if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(hex.EncodeToString(s[:])+"  control-plane-linux-amd64\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestDeployAndRollback(t *testing.T) {
	tmp := t.TempDir()
	ssh := filepath.Join(tmp, "ssh")
	if err := os.WriteFile(ssh, []byte(fakeSSH), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEPLOY_SSH", ssh)
	srv := filepath.Join(tmp, "srv")
	// the "server" is healthy unless $srv/unhealthy-<version of the installed binary> exists
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bin, _ := os.ReadFile(filepath.Join(srv, "bin", "control-plane"))
		_, rest, _ := strings.Cut(string(bin), `echo "control-plane `)
		ver, _, _ := strings.Cut(rest, `"`)
		if _, err := os.Stat(filepath.Join(srv, "unhealthy-"+ver)); err == nil || ver == "" {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer hs.Close()
	var log bytes.Buffer
	env := map[string]string{"VIBECHAT_CLOUDRU_KEY": "secret-value-1"}
	base := Options{Edition: "../../examples/saas-ru.edition.json", Host: "box", User: "u", Port: 22, Arch: "amd64", Dir: srv,
		Stop: "rm -f " + srv + "/running", Start: "cat " + srv + "/bin/control-plane | head -c 0; touch " + srv + "/running",
		HealthURL: hs.URL, HealthTimeout: 2 * time.Second, Keep: 2, Out: &log, AllowedSigners: "allowed_signers", RepoDir: ".",
		Getenv: func(k string) string { return env[k] }}
	o := base
	o.From = release(t, "v1")
	if err := Run(o); err != nil {
		t.Fatalf("first deploy: %v\n%s", err, log.String())
	}
	if err := os.WriteFile(filepath.Join(srv, "data", "db"), []byte("state-v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	envFile, _ := os.ReadFile(filepath.Join(srv, "control-plane.env"))
	st, _ := os.Stat(filepath.Join(srv, "control-plane.env"))
	if !strings.Contains(string(envFile), "VIBECHAT_CLOUDRU_KEY=secret-value-1") || st.Mode().Perm() != 0o600 {
		t.Fatalf("env file %v: %s", st.Mode(), envFile)
	}
	if strings.Contains(log.String(), "secret-value-1") {
		t.Fatal("a secret value reached the log")
	}
	// v2 is unhealthy: the deploy fails and v1 comes back with its data
	if err := os.WriteFile(filepath.Join(srv, "unhealthy-v2"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	o = base
	o.From = release(t, "v2")
	o.Now = func() time.Time { return time.Now().Add(time.Hour) }
	err := Run(o)
	if err == nil || !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("want a rollback, got %v\n%s", err, log.String())
	}
	bin, _ := os.ReadFile(filepath.Join(srv, "bin", "control-plane"))
	if !strings.Contains(string(bin), "control-plane v1") {
		t.Fatal("the previous binary is not back")
	}
	if db, _ := os.ReadFile(filepath.Join(srv, "data", "db")); string(db) != "state-v1" {
		t.Fatalf("data not restored: %q", db)
	}
	if _, err := os.Stat(filepath.Join(srv, "running")); err != nil {
		t.Fatal("the previous version was not started again")
	}
	// v3 is healthy
	o = base
	o.From = release(t, "v3")
	o.Now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	if err := Run(o); err != nil {
		t.Fatalf("v3: %v", err)
	}
	snaps, _ := filepath.Glob(filepath.Join(srv, "backups", "*.tar.gz"))
	if len(snaps) > 2 {
		t.Fatalf("keep 2 backups, have %d", len(snaps))
	}
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.org", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.org")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

func TestSignedEditionCommits(t *testing.T) {
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("no ssh-keygen")
	}
	repo := t.TempDir()
	key := filepath.Join(t.TempDir(), "op")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	pub, _ := os.ReadFile(key + ".pub")
	raw, _ := os.ReadFile("../../examples/saas-eu.edition.json")
	ed := strings.Replace(string(raw), `"schemaVersion": 1,`, `"schemaVersion": 1, "security": "hardware",`, 1)
	_ = os.WriteFile(filepath.Join(repo, "edition.json"), []byte(ed), 0o644)
	_ = os.WriteFile(filepath.Join(repo, "allowed_signers"), []byte("operator@example.org "+string(pub)), 0o644)
	git(t, repo, "init", "-q", "-b", "main")
	git(t, repo, "add", ".")
	git(t, repo, "-c", "commit.gpgsign=false", "commit", "-q", "-m", "unsigned")
	var log bytes.Buffer
	o := Options{Edition: filepath.Join(repo, "edition.json"), RepoDir: repo, AllowedSigners: "allowed_signers", Out: &log, DryRun: true, From: release(t, "v1"), Arch: "amd64", Dir: "/opt/x", Getenv: func(string) string { return "" }}
	if err := Run(o); err == nil || !strings.Contains(err.Error(), "not signed by an allowed signer") {
		t.Fatalf("unsigned commit: %v", err)
	}
	_ = os.WriteFile(filepath.Join(repo, "edition.json"), []byte(ed+"\n"), 0o644)
	git(t, repo, "-c", "gpg.format=ssh", "-c", "user.signingkey="+key, "commit", "-q", "-S", "-am", "signed")
	log.Reset()
	if err := Run(o); err != nil {
		t.Fatalf("signed commit: %v\n%s", err, log.String())
	}
	if !strings.Contains(log.String(), "signed by an allowed signer: ok") || !strings.Contains(log.String(), "dry run") {
		t.Fatal(log.String())
	}
}

func TestSettingsFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "deploy.env")
	_ = os.WriteFile(f, []byte("# comment\nDEPLOY_DIR=/srv/cp\nCP_DRIVER=process\n\nCP_HTTP=127.0.0.1:9000\n"), 0o644)
	opts, set, err := loadSettings(f)
	if err != nil || opts["DEPLOY_DIR"] != "/srv/cp" || len(set) != 2 || set[0] != "CP_DRIVER=process" {
		t.Fatalf("%v %v %v", err, opts, set)
	}
	_ = os.WriteFile(f, []byte("not a setting\n"), 0o644)
	if _, _, err := loadSettings(f); err == nil {
		t.Fatal("bad line accepted")
	}
}
