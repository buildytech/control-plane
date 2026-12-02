// Package deploy is `control-plane deploy` (ADR 0004 section 6): the whole deploy of an edition from a Git
// repository, so a CI file on any forge only calls the binary. SaaS editions deploy the control plane; private editions
// (private-server, private-browser) deploy the vibechat-server package, see private.go. It checks the edition and the license, verifies the
// signature of the last edition.json commit when security is not basic, downloads the release and verifies SHA256SUMS,
// uploads the binary, the edition, the license and the secrets over SSH, snapshots the data, restarts, health-checks
// and rolls back on failure. Secret values come from the environment of the job and are written to the server
// through SSH stdin (mode 0600), never in argv or logs.
package deploy

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/buildytech/control-plane/internal/edition"
	"github.com/buildytech/control-plane/internal/install"
	"github.com/buildytech/control-plane/internal/license"
)

// Options of a deploy.
type Options struct {
	Edition, License        string
	Host, User, SSHKey      string
	Port                    int
	KnownHosts              string
	Version, Repo, From     string
	Arch                    string
	Dir                     string
	Stop, Start             string
	HealthURL               string
	HealthTimeout           time.Duration
	SecretsAge, AgeIdentity string
	AllowedSigners, RepoDir string
	ServerVersion           string   // private editions: release tag (vX.Y.Z) or latest of the vibechat-server package
	ServerRepo              string   // private editions: where that release lives (default buildytech/vibechat-desktop)
	TLS                     string   // private-browser: caddy (install and configure Caddy) or none (you run your own proxy)
	Set                     []string // KEY=VALUE, non-secret settings of the env file
	Secrets                 []string // extra secret names taken from the environment
	Keep                    int
	DryRun                  bool
	Getenv                  func(string) string
	Out                     io.Writer
	HTTP                    *http.Client
	Now                     func() time.Time
	LicenseKeys             map[string]ed25519.PublicKey // tests only; nil = embedded keys
	licenseUpdatesUntil     time.Time
	licenseChecked          bool
	priv                    privatePaths // tests only; zero = the real paths of the package
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

// Main parses the flags and deploys. Defaults come from the environment and from a committed settings file
// (deploy.env: DEPLOY_* options and non-secret KEY=VALUE settings of the server), so CI files stay thin. Secret values
// come from the environment, or from DEPLOY_SECRETS_JSON (GitHub: toJSON(secrets)), and are never printed.
func Main(args []string, out io.Writer) error {
	o := Options{Out: out, HTTP: &http.Client{Timeout: 5 * time.Minute}, Now: time.Now}
	file, fileSet, err := loadSettings(os.Getenv("DEPLOY_SETTINGS"))
	if err != nil {
		return err
	}
	secretsJSON := map[string]string{}
	if raw := os.Getenv("DEPLOY_SECRETS_JSON"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &secretsJSON); err != nil {
			return errors.New("DEPLOY_SECRETS_JSON: not a JSON object of strings")
		}
	}
	o.Getenv = func(k string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return secretsJSON[k]
	}
	env := func(k, def string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		if v := file[k]; v != "" {
			return v
		}
		return def
	}
	fs := flag.NewFlagSet("deploy", flag.ContinueOnError)
	fs.StringVar(&o.Edition, "edition", env("DEPLOY_EDITION", "edition.json"), "edition.json")
	fs.StringVar(&o.License, "license", env("DEPLOY_LICENSE", ""), "license.json (without one the server runs in base mode)")
	fs.StringVar(&o.Host, "host", env("VPS_HOST", ""), "server host")
	fs.StringVar(&o.User, "user", env("VPS_USER", ""), "SSH user")
	port, _ := strconv.Atoi(env("DEPLOY_PORT", "22"))
	fs.IntVar(&o.Port, "port", port, "SSH port")
	fs.StringVar(&o.SSHKey, "ssh-key", env("DEPLOY_SSH_KEY_FILE", ""), "SSH private key file")
	fs.StringVar(&o.KnownHosts, "known-hosts", env("DEPLOY_KNOWN_HOSTS_FILE", ""), "known_hosts file pinning the server key (recommended; else accept-new)")
	fs.StringVar(&o.Version, "version", env("DEPLOY_VERSION", "latest"), "release tag (vX.Y.Z) or latest")
	fs.StringVar(&o.Repo, "repo", "buildytech/control-plane", "release repository")
	fs.StringVar(&o.From, "from", "", "local folder with control-plane-linux-<arch> and SHA256SUMS (private editions also vibechat-server-linux-amd64.deb, listed in the same SHA256SUMS) instead of the releases")
	fs.StringVar(&o.Arch, "arch", env("DEPLOY_ARCH", "amd64"), "server architecture: amd64 or arm64")
	fs.StringVar(&o.Dir, "dir", env("DEPLOY_DIR", "/opt/vibebuildy"), "install folder on the server")
	fs.StringVar(&o.Stop, "stop", env("DEPLOY_STOP", ""), "command that stops the service (default by profile: SaaS sudo systemctl stop control-plane; private systemctl stop vibechat-server)")
	fs.StringVar(&o.Start, "start", env("DEPLOY_START", ""), "command that starts the service (default by profile, as --stop)")
	fs.StringVar(&o.HealthURL, "health-url", env("DEPLOY_HEALTH_URL", ""), "health URL, checked on the server (default by profile: SaaS http://127.0.0.1:8090/_cp/healthz; private http://127.0.0.1:18120/runtime/v1/host/hello)")
	fs.StringVar(&o.ServerVersion, "server-version", env("DEPLOY_SERVER_VERSION", "latest"), "private editions: vibechat-server release tag (vX.Y.Z) or latest")
	fs.StringVar(&o.ServerRepo, "server-repo", "buildytech/vibechat-desktop", "private editions: repository of the vibechat-server releases")
	fs.StringVar(&o.TLS, "tls", env("DEPLOY_TLS", ""), "private-browser: caddy (default: Caddy on the server serves your domain with automatic TLS) or none (your own reverse proxy)")
	ht, err := time.ParseDuration(env("DEPLOY_HEALTH_TIMEOUT", "60s"))
	if err != nil {
		return fmt.Errorf("DEPLOY_HEALTH_TIMEOUT: %w", err)
	}
	fs.DurationVar(&o.HealthTimeout, "health-timeout", ht, "how long to wait for health")
	fs.StringVar(&o.SecretsAge, "secrets-age", env("DEPLOY_SECRETS_AGE", ""), "age-encrypted env file (to the server's recipient), decrypted on the server")
	fs.StringVar(&o.AgeIdentity, "age-identity", env("DEPLOY_AGE_IDENTITY", "/etc/vibebuildy/age.key"), "age identity on the server")
	fs.StringVar(&o.AllowedSigners, "allowed-signers", env("DEPLOY_ALLOWED_SIGNERS", "allowed_signers"), "SSH allowed signers of edition commits (security hardware or max)")
	fs.StringVar(&o.RepoDir, "repo-dir", ".", "Git checkout holding the edition (signature check)")
	fs.IntVar(&o.Keep, "keep", 5, "backups to keep on the server")
	fs.BoolVar(&o.DryRun, "dry-run", env("DEPLOY_DRY_RUN", "") == "1" || env("DEPLOY_DRY_RUN", "") == "true", "check and download only, print the plan, touch no server")
	var set, sec multi
	fs.Var(&set, "set", "KEY=VALUE non-secret setting for the env file (repeat), e.g. CP_DRIVER=process")
	fs.Var(&sec, "secret", "extra secret NAME taken from the environment (repeat)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	o.Set, o.Secrets = append(fileSet, set...), sec
	return Run(o)
}

// loadSettings reads deploy.env (path, or ./deploy.env when it exists): DEPLOY_* keys are options, other keys are
// server settings for the env file. Secrets do not belong there (the file is committed).
func loadSettings(path string) (map[string]string, []string, error) {
	opts := map[string]string{}
	var set []string
	if path == "" {
		if _, err := os.Stat("deploy.env"); err != nil {
			return opts, nil, nil
		}
		path = "deploy.env"
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	for i, l := range strings.Split(string(raw), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		k, v, ok := strings.Cut(l, "=")
		if !ok || !nameRe.MatchString(k) {
			return nil, nil, fmt.Errorf("%s:%d: KEY=VALUE", path, i+1)
		}
		if strings.HasPrefix(k, "DEPLOY_") {
			opts[k] = v
		} else {
			set = append(set, k+"="+v)
		}
	}
	return opts, set, nil
}

func (o *Options) logf(format string, a ...any) { fmt.Fprintf(o.Out, format+"\n", a...) }

// Run deploys.
func Run(o Options) error {
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	if o.Out == nil {
		o.Out = os.Stdout
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.HTTP == nil {
		o.HTTP = &http.Client{Timeout: 5 * time.Minute}
	}
	if o.Arch != "amd64" && o.Arch != "arm64" {
		return errors.New("--arch: amd64 or arm64")
	}
	// 1. edition and license
	ed, err := edition.Load(o.Edition)
	if err != nil {
		return err
	}
	if ed.SaaS() {
		if o.Stop == "" {
			o.Stop = "sudo systemctl stop control-plane"
		}
		if o.Start == "" {
			o.Start = "sudo systemctl start control-plane"
		}
		if o.HealthURL == "" {
			o.HealthURL = "http://127.0.0.1:8090/_cp/healthz"
		}
	}
	var lic []byte
	if o.License != "" {
		if lic, err = os.ReadFile(o.License); err != nil {
			return err
		}
		if err := o.checkLicense(ed, lic); err != nil {
			return err
		}
	} else {
		o.logf("license: none given: the server will run in base mode (one user, no paid content)")
	}
	o.logf("edition: %s (%s), security %s: ok", ed.Edition, ed.Profile, ed.SecurityLevel())
	// 2. signed edition commits
	if err := o.verifySignature(ed); err != nil {
		return err
	}
	// 3. release
	bin, ver, err := o.release()
	if err != nil {
		return err
	}
	if !ed.SaaS() {
		return o.runPrivate(ed, lic, bin, ver)
	}
	// 4. env file
	envFile, names, err := o.envFile(ed)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(o.Edition)
	if err != nil {
		return err
	}
	plan := []string{
		fmt.Sprintf("upload control-plane %s (%d bytes, sha256 ok), edition.json%s and the env file (%d secrets: %s) to %s@%s:%s",
			ver, len(bin), map[bool]string{true: ", license.json", false: ""}[lic != nil], len(names), strings.Join(names, " "), o.User, o.Host, o.Dir),
		"stop: " + o.Stop,
		"snapshot " + o.Dir + "/data and the current files to " + o.Dir + "/backups/",
		"swap in the new files (the snapshot keeps the previous ones)",
		"start: " + o.Start,
		fmt.Sprintf("health: %s within %s, else roll back (previous files and the data snapshot) and fail", o.HealthURL, o.HealthTimeout),
	}
	if o.SecretsAge != "" {
		plan[0] += fmt.Sprintf("; %s decrypted on the server with %s", filepath.Base(o.SecretsAge), o.AgeIdentity)
	}
	if o.DryRun {
		o.logf("dry run: the plan")
		for i, p := range plan {
			o.logf("  %d. %s", i+1, p)
		}
		return nil
	}
	if o.Host == "" || o.User == "" {
		return errors.New("--host and --user (VPS_HOST, VPS_USER) are required")
	}
	return o.remote(bin, raw, lic, envFile, ver)
}

func (o *Options) checkLicense(ed *edition.Edition, raw []byte) error {
	keys := license.Trusted()
	if o.LicenseKeys != nil {
		keys = o.LicenseKeys
	}
	p, kid, err := license.Verify(raw, keys)
	if err != nil {
		return err
	}
	if ps := edition.Check(ed, &edition.LicenseFacts{Tier: p.Tier, Host: p.Host}); len(ps) > 0 {
		return ps.Err()
	}
	o.licenseUpdatesUntil, o.licenseChecked = p.UpdatesUntil, true
	o.logf("license: %s for %s (key %s), updates until %s: ok", p.Tier, p.Host, kid, p.UpdatesUntil.Format("2006-01-02"))
	return nil
}

// verifySignature: when security is hardware or max, the last commit that touched edition.json must be signed by a
// key in allowed_signers (git verify-commit with gpg.format=ssh); max needs two allowed signers.
func (o *Options) verifySignature(ed *edition.Edition) error {
	lvl := ed.SecurityLevel()
	if lvl == "basic" {
		o.logf("signature: not required (security basic)")
		return nil
	}
	signers := o.AllowedSigners
	if !filepath.IsAbs(signers) {
		signers = filepath.Join(o.RepoDir, signers)
	}
	raw, err := os.ReadFile(signers)
	if err != nil {
		return fmt.Errorf("security %s: allowed signers: %w (hint: commit an allowed_signers file with the operators' SSH keys, ed25519-sk recommended)", lvl, err)
	}
	n := 0
	for _, l := range strings.Split(string(raw), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			n++
		}
	}
	if n == 0 || (lvl == "max" && n < 2) {
		return fmt.Errorf("security %s needs %d allowed signer(s), %s has %d", lvl, map[bool]int{true: 2, false: 1}[lvl == "max"], o.AllowedSigners, n)
	}
	rel, err := filepath.Rel(o.RepoDir, o.Edition)
	if err != nil || strings.HasPrefix(rel, "..") {
		rel = o.Edition
	}
	sha, err := gitOut(o.RepoDir, "log", "-1", "--format=%H", "--", rel)
	if err != nil || sha == "" {
		return fmt.Errorf("security %s: no commit of %s found (hint: deploy from a Git checkout with full history, fetch-depth: 0)", lvl, rel)
	}
	abs, _ := filepath.Abs(signers)
	if _, err := gitOut(o.RepoDir, "-c", "gpg.format=ssh", "-c", "gpg.ssh.allowedSignersFile="+abs, "verify-commit", sha); err != nil {
		return fmt.Errorf("security %s: commit %s (the last change of %s) is not signed by an allowed signer: %v (hint: git config gpg.format ssh; git config user.signingkey <your ed25519-sk key>; git commit -S)", lvl, sha[:12], rel, err)
	}
	o.logf("signature: commit %s of %s signed by an allowed signer: ok", sha[:12], rel)
	return nil
}

func gitOut(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%v: %s", err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

var tagRe = regexp.MustCompile(`^v\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$`)

// release returns the verified binary and its version.
func (o *Options) release() ([]byte, string, error) {
	name := "control-plane-linux-" + o.Arch
	var bin, sums []byte
	var err error
	ver := o.Version
	if o.From != "" {
		if bin, err = os.ReadFile(filepath.Join(o.From, name)); err != nil {
			return nil, "", err
		}
		if sums, err = os.ReadFile(filepath.Join(o.From, "SHA256SUMS")); err != nil {
			return nil, "", err
		}
		ver = "local:" + o.From
	} else {
		if ver != "latest" && !tagRe.MatchString(ver) {
			return nil, "", fmt.Errorf("--version: vX.Y.Z or latest, not %q", ver)
		}
		rel, err := o.releaseInfo(ver)
		if err != nil {
			return nil, "", err
		}
		ver = rel.Tag
		if o.licenseChecked && !rel.Published.IsZero() && rel.Published.After(o.licenseUpdatesUntil) {
			return nil, "", fmt.Errorf("release %s was published on %s, after the license's updates period (until %s): deploy an earlier version or renew the license",
				ver, rel.Published.Format("2006-01-02"), o.licenseUpdatesUntil.Format("2006-01-02"))
		}
		base := "https://github.com/" + o.Repo + "/releases/download/" + ver + "/"
		if bin, err = o.get(base + name); err != nil {
			return nil, "", err
		}
		if sums, err = o.get(base + "SHA256SUMS"); err != nil {
			return nil, "", err
		}
	}
	if err := VerifySum(sums, name, bin); err != nil {
		return nil, "", err
	}
	o.logf("release: %s %s, sha256 matches SHA256SUMS: ok", ver, name)
	return bin, ver, nil
}

// VerifySum checks data against the line of name in a SHA256SUMS file.
func VerifySum(sums []byte, name string, data []byte) error {
	sum := sha256.Sum256(data)
	got := hex.EncodeToString(sum[:])
	for _, l := range strings.Split(string(sums), "\n") {
		f := strings.Fields(l)
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == name {
			if f[0] != got {
				return fmt.Errorf("checksum mismatch for %s: not deploying", name)
			}
			return nil
		}
	}
	return fmt.Errorf("%s is not in SHA256SUMS: not deploying", name)
}

// Release is a published release.
type Release struct {
	Tag        string    `json:"tag_name"`
	Published  time.Time `json:"published_at"`
	Prerelease bool      `json:"prerelease"`
	Draft      bool      `json:"draft"`
}

func (o *Options) releaseInfo(ver string) (Release, error) {
	u := "https://api.github.com/repos/" + o.Repo + "/releases/tags/" + ver
	if ver == "latest" {
		u = "https://api.github.com/repos/" + o.Repo + "/releases/latest"
	}
	var r Release
	raw, err := o.get(u)
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(raw, &r); err != nil || r.Tag == "" {
		return r, fmt.Errorf("release %s: unexpected answer from %s", ver, u)
	}
	return r, nil
}

func (o *Options) get(u string) ([]byte, error) {
	req, _ := http.NewRequest(http.MethodGet, u, nil)
	req.Header.Set("User-Agent", "control-plane-deploy")
	res, err := o.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", u, res.Status)
	}
	return io.ReadAll(io.LimitReader(res.Body, 512<<20))
}

var nameRe = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

// envFile builds the server's env file: the install's settings plus the secret values present in the environment.
// It returns the names of the secrets it carries (never their values).
func (o *Options) envFile(ed *edition.Edition) ([]byte, []string, error) {
	settings := map[string]string{
		"CP_EDITION":    o.Dir + "/edition.json",
		"CP_DATA":       o.Dir + "/data",
		"CP_LICENSE":    o.Dir + "/license.json",
		"CP_HTTP":       "127.0.0.1:8090",
		"CP_PUBLIC_URL": "https://" + ed.Branding.AppDomain,
		"CP_DRIVER":     "incus",
	}
	for _, kv := range o.Set {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || !nameRe.MatchString(k) || strings.ContainsAny(v, "\n\r") {
			return nil, nil, fmt.Errorf("--set %q: KEY=VALUE", k)
		}
		settings[k] = v
	}
	names := install.SecretNames(ed)
	for _, n := range o.Secrets {
		if !nameRe.MatchString(n) {
			return nil, nil, fmt.Errorf("--secret %q: an environment variable name", n)
		}
		names = append(names, n)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# written by control-plane deploy for edition %s; mode 0600, never commit\n", ed.Edition)
	keys := make([]string, 0, len(settings))
	for k := range settings {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=%s\n", k, settings[k])
	}
	var carried []string
	seen := map[string]bool{}
	for _, n := range names {
		if seen[n] {
			continue
		}
		seen[n] = true
		v := o.Getenv(n)
		if v == "" {
			continue
		}
		if strings.ContainsAny(v, "\n\r") {
			return nil, nil, fmt.Errorf("secret %s has a line break", n)
		}
		fmt.Fprintf(&b, "%s=%s\n", n, v)
		carried = append(carried, n)
	}
	if o.SecretsAge == "" && len(carried) == 0 {
		o.logf("warning: no secret values in the environment (%s): the server keeps none", strings.Join(names, " "))
	}
	return []byte(b.String()), carried, nil
}
