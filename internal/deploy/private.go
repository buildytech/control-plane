package deploy

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/buildytech/control-plane/internal/edition"
	"github.com/buildytech/control-plane/internal/install"
)

// Private editions (private-server, private-browser) have no control plane: the server is vibechat-server alone, the
// .deb of buildytech/vibechat-desktop (it carries the cursor-sdk-bridge). The deploy goes the same SSH way as the SaaS
// one (the same checks of edition, license and signed commits, checksums, snapshot, health, rollback), with these
// differences:
//
//   - what is uploaded: the vibechat-server .deb and the control-plane binary (it runs `install --apply` on the server:
//     the edition into the server's contour, CURSOR_API_KEY into the secrets file and out of the env file), the
//     edition, the license, and the env file with the provider keys named by the edition;
//   - the server side runs as root (directly for root, `sudo -n` for another user): apt-get install of the package, a
//     systemd drop-in (EnvironmentFile and, for private-browser, the allowed host and the sign-in form), Caddy;
//   - SaaS-only things do not exist here: tenants, billing, CP_MASTER_KEY, the control plane service.
//
// Secrets: VPS_HOST, VPS_USER, SSH key, known_hosts, the license, CURSOR_API_KEY (cursor-sdk in runtimes) and the
// providers' keyEnv. They travel on SSH stdin, never in argv or logs.

const (
	privateService   = "vibechat-server"
	privateHealthURL = "http://127.0.0.1:18120/runtime/v1/host/hello"
	privateDeb       = "vibechat-server-linux-amd64.deb"
)

// privatePaths are the places of the package on the server; the zero value means the real ones (tests change them).
type privatePaths struct {
	Data, DropinDir, OSRelease, Caddyfile string
}

func (p privatePaths) withDefaults() privatePaths {
	if p.Data == "" {
		p.Data = "/var/lib/vibechat"
	}
	if p.DropinDir == "" {
		p.DropinDir = "/etc/systemd/system/" + privateService + ".service.d"
	}
	if p.OSRelease == "" {
		p.OSRelease = "/etc/os-release"
	}
	if p.Caddyfile == "" {
		p.Caddyfile = "/etc/caddy/Caddyfile"
	}
	return p
}

// tlsMode is the proxy mode: caddy for private-browser unless set otherwise; a private-server is reached over its SSH
// tunnel and has none.
func (o *Options) tlsMode(ed *edition.Edition) (string, error) {
	switch o.TLS {
	case "":
		if ed.Profile == "private-browser" {
			return "caddy", nil
		}
		return "none", nil
	case "caddy":
		if ed.Profile != "private-browser" {
			return "", fmt.Errorf("--tls caddy: only for private-browser (a %s is reached over its SSH tunnel)", ed.Profile)
		}
		return "caddy", nil
	case "none":
		return "none", nil
	}
	return "", errors.New("--tls: caddy or none")
}

// privateEnvFile is the server's env file: the secret values present in the environment, nothing else (the
// install writes the rest). It returns the names it carries.
func (o *Options) privateEnvFile(ed *edition.Edition) ([]byte, []string, []string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "# written by control-plane deploy for edition %s; mode 0600, never commit\n", ed.Edition)
	var carried, missing []string
	for _, n := range install.SecretNames(ed) {
		v := o.Getenv(n)
		if v == "" {
			missing = append(missing, n)
			continue
		}
		if strings.ContainsAny(v, "\n\r") {
			return nil, nil, nil, fmt.Errorf("secret %s has a line break", n)
		}
		fmt.Fprintf(&b, "%s=%s\n", n, v)
		carried = append(carried, n)
	}
	for _, n := range o.Secrets {
		if !nameRe.MatchString(n) {
			return nil, nil, nil, fmt.Errorf("--secret %q: an environment variable name", n)
		}
		if v := o.Getenv(n); v != "" && !strings.ContainsAny(v, "\n\r") {
			fmt.Fprintf(&b, "%s=%s\n", n, v)
			carried = append(carried, n)
		}
	}
	return []byte(b.String()), carried, missing, nil
}

// serverRelease returns the verified vibechat-server .deb and its release tag.
func (o *Options) serverRelease() ([]byte, string, error) {
	var deb, sums []byte
	var err error
	ver := o.ServerVersion
	if ver == "" {
		ver = "latest"
	}
	if o.From != "" {
		if deb, err = os.ReadFile(filepath.Join(o.From, privateDeb)); err != nil {
			return nil, "", err
		}
		if sums, err = os.ReadFile(filepath.Join(o.From, "SHA256SUMS")); err != nil {
			return nil, "", err
		}
		ver = "local:" + o.From
	} else {
		if ver != "latest" && !tagRe.MatchString(ver) {
			return nil, "", fmt.Errorf("--server-version: vX.Y.Z or latest, not %q", ver)
		}
		repo := o.ServerRepo
		if repo == "" {
			repo = "buildytech/vibechat-desktop"
		}
		saved := o.Repo
		o.Repo = repo
		rel, err := o.releaseInfo(ver)
		o.Repo = saved
		if err != nil {
			return nil, "", err
		}
		ver = rel.Tag
		if o.licenseChecked && !rel.Published.IsZero() && rel.Published.After(o.licenseUpdatesUntil) {
			return nil, "", fmt.Errorf("vibechat-server %s was published on %s, after the license's updates period (until %s): use an earlier --server-version or renew the license",
				ver, rel.Published.Format("2006-01-02"), o.licenseUpdatesUntil.Format("2006-01-02"))
		}
		base := "https://github.com/" + repo + "/releases/download/" + ver + "/"
		if deb, err = o.get(base + privateDeb); err != nil {
			return nil, "", err
		}
		if sums, err = o.get(base + "SHA256SUMS"); err != nil {
			return nil, "", err
		}
	}
	if err := VerifySum(sums, privateDeb, deb); err != nil {
		return nil, "", err
	}
	o.logf("server package: %s %s, sha256 matches SHA256SUMS: ok", ver, privateDeb)
	return deb, ver, nil
}

func (o *Options) runPrivate(ed *edition.Edition, lic, cp []byte, cpVer string) error {
	if o.Arch != "amd64" {
		return errors.New("--arch: the vibechat-server package exists for amd64 only")
	}
	tls, err := o.tlsMode(ed)
	if err != nil {
		return err
	}
	if ed.Profile == "private-browser" && (ed.Branding == nil || ed.Branding.AppDomain == "") {
		return errors.New("private-browser: edition.json needs branding.appDomain (the domain you serve; the A record points at the server)")
	}
	for _, v := range []string{o.Stop, o.Start, o.HealthURL} {
		if strings.Contains(v, "control-plane") || strings.Contains(v, ":8090") {
			return fmt.Errorf("edition %s is private: DEPLOY_STOP, DEPLOY_START and DEPLOY_HEALTH_URL are SaaS settings (%q): remove them from deploy.env", ed.Edition, v)
		}
	}
	if o.Stop == "" {
		o.Stop = "systemctl stop " + privateService
	}
	if o.Start == "" {
		o.Start = "systemctl start " + privateService
	}
	if o.HealthURL == "" {
		o.HealthURL = privateHealthURL
	}
	if d := domainOf(ed); d != "" && !hostRe.MatchString(d) {
		return fmt.Errorf("branding.appDomain %q is not a plain host name", d)
	}
	deb, serverVer, err := o.serverRelease()
	if err != nil {
		return err
	}
	envFile, names, missing, err := o.privateEnvFile(ed)
	if err != nil {
		return err
	}
	if o.SecretsAge == "" {
		for _, m := range missing {
			if m == ed.CursorSDKKey() && m != "" {
				o.logf("notice: no %s: the Cursor agent will need its key set in Settings > Models and keys after the deploy", m)
			} else {
				o.logf("notice: no %s: the models of that provider stay off until the key is set", m)
			}
		}
	}
	raw, err := os.ReadFile(o.Edition)
	if err != nil {
		return err
	}
	o.logf("private edition %s (%s): runtimes %s, TLS %s", ed.Edition, ed.Profile, strings.Join(ed.Runtimes, "+"), tls)
	sort.Strings(names)
	plan := []string{
		fmt.Sprintf("upload the vibechat-server package %s (%d bytes, sha256 ok), control-plane %s (%d bytes, sha256 ok), edition.json%s and the env file (%d secrets: %s) to %s@%s:%s",
			serverVer, len(deb), cpVer, len(cp), map[bool]string{true: ", license.json", false: ""}[lic != nil], len(names), strings.Join(names, " "), o.User, o.Host, o.Dir),
		"as root on the server (Debian 13 only): stop: " + o.Stop,
		"snapshot the data's settings and secrets (" + o.priv.withDefaults().Data + ") and the current files to " + o.Dir + "/backups/",
		"apt-get install the package, put the files in place, run: control-plane install --edition edition.json --apply (edition into the contour, " + cursorName(ed) + " into the secrets file and out of the env file)",
		"systemd drop-in: EnvironmentFile " + o.Dir + "/vibechat-server.env" + map[bool]string{true: ", allowed host " + domainOf(ed) + ", browser sign-in form", false: ""}[ed.Profile == "private-browser"],
		"first install only: a sign-in token is written to " + o.Dir + "/first-login-token (root only, never shown in this log)",
		"start: " + o.Start,
		fmt.Sprintf("health: %s within %s, else roll back (previous package, files, settings) and fail", o.HealthURL, o.HealthTimeout),
	}
	if tls == "caddy" {
		plan = append(plan, "Caddy: install it if missing and serve "+domainOf(ed)+" (automatic TLS) to 127.0.0.1:18120; ports 80 and 443 must be free")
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
	return o.remotePrivate(ed, tls, deb, cp, raw, lic, envFile, serverVer)
}

func cursorName(ed *edition.Edition) string {
	if k := ed.CursorSDKKey(); k != "" {
		return k
	}
	return "(no Cursor key: cursor-sdk is not a runtime)"
}

var hostRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$`)

func domainOf(ed *edition.Edition) string {
	if ed.Branding == nil {
		return ""
	}
	return ed.Branding.AppDomain
}

// asRoot makes the remote command run as root: as is for root, through sudo -n for another user.
func (o *Options) asRoot(cmd string) string {
	if o.User == "root" {
		return cmd
	}
	return "sudo -n sh -c " + quote(cmd)
}

func (o *Options) uploadRoot(data []byte, remote string, private bool) error {
	cmd := "cat > " + quote(remote)
	if private {
		cmd = "umask 077; " + cmd
	}
	return o.ssh(bytes.NewReader(data), o.asRoot(cmd))
}

func (o *Options) phasePrivate(name string) error {
	o.logf("server: %s", name)
	return o.ssh(nil, o.asRoot("sh "+quote(o.Dir+"/deploy.sh")+" "+name))
}

func (o *Options) remotePrivate(ed *edition.Edition, tls string, deb, cp, edRaw, lic, envFile []byte, ver string) error {
	ts := o.Now().UTC().Format("20060102T150405Z")
	in := o.Dir + "/incoming/"
	o.logf("server: %s@%s:%d, %s", o.User, o.Host, o.Port, o.Dir)
	if err := o.ssh(nil, o.asRoot("mkdir -p "+quote(o.Dir)+" && chmod 755 "+quote(o.Dir))); err != nil {
		return err
	}
	if err := o.uploadRoot([]byte(o.privateScript(ed, tls, ts)), o.Dir+"/deploy.sh", true); err != nil {
		return err
	}
	if err := o.phasePrivate("prepare"); err != nil {
		return err
	}
	o.logf("server: upload")
	if err := o.uploadRoot(deb, in+privateDeb, true); err != nil {
		return err
	}
	if err := o.uploadRoot(cp, in+"control-plane", true); err != nil {
		return err
	}
	if err := o.uploadRoot(edRaw, in+"edition.json", false); err != nil {
		return err
	}
	if lic != nil {
		if err := o.uploadRoot(lic, in+"license.json", false); err != nil {
			return err
		}
	}
	if err := o.uploadRoot(envFile, in+"vibechat-server.env", true); err != nil {
		return err
	}
	if o.SecretsAge != "" {
		raw, err := os.ReadFile(o.SecretsAge)
		if err != nil {
			return err
		}
		if err := o.uploadRoot(raw, in+"secrets.age", true); err != nil {
			return err
		}
	}
	if err := o.phasePrivate("stage"); err != nil {
		return fmt.Errorf("staging failed, nothing changed on the server: %w", err)
	}
	swapErr := o.phasePrivate("swap")
	healthErr := swapErr
	if swapErr == nil {
		healthErr = o.phasePrivate("health")
	}
	if healthErr != nil {
		o.logf("deploy failed (%v): rolling back to snapshot %s", healthErr, ts)
		if err := o.phasePrivate("rollback"); err != nil {
			return fmt.Errorf("deploy failed and the ROLLBACK FAILED too (%v): snapshot %s/backups/%s.tar.gz", err, o.Dir, ts)
		}
		if err := o.phasePrivate("health"); err != nil {
			o.logf("warning: after the rollback the previous version is not healthy either (first install?)")
		}
		_ = o.phasePrivate("prune")
		return fmt.Errorf("deploy of %s failed, rolled back to the previous version: %v", ver, healthErr)
	}
	if err := o.phasePrivate("commit"); err != nil {
		o.logf("warning: could not record this package for rollbacks: %v", err)
	}
	_ = o.phasePrivate("prune")
	if tls == "caddy" {
		if err := o.phasePrivate("proxy"); err != nil {
			return fmt.Errorf("%s is deployed and healthy, but Caddy for %s could not be set up (your own proxy: DEPLOY_TLS=none): %w", ver, domainOf(ed), err)
		}
	}
	o.logf("deployed %s to %s: healthy", ver, o.Host)
	return nil
}

// privateScript is the server side of a private deploy, run as root by phase (POSIX sh). The snapshot holds the files
// being replaced (backups/<ts>.tar.gz) and the server's settings and secrets (backups/<ts>.state.tar.gz: contour.json,
// agents.json, secrets, auth, instance-id; never the projects); a rollback restores both and reinstalls the package
// that was deployed before (backups/deb-<ts>.deb, kept by `commit`).
func (o *Options) privateScript(ed *edition.Edition, tls, ts string) string {
	p := o.priv.withDefaults()
	browser := "0"
	if ed.Profile == "private-browser" {
		browser = "1"
	}
	r := strings.NewReplacer(
		"@D@", quote(o.Dir), "@TS@", quote(ts), "@DATA@", quote(p.Data), "@DROPIN@", quote(p.DropinDir),
		"@OSREL@", quote(p.OSRelease), "@CADDYFILE@", quote(p.Caddyfile), "@DOMAIN@", quote(domainOf(ed)), "@DOMAIN_RAW@", domainOf(ed), "@BROWSER@", browser,
		"@AGEID@", quote(o.AgeIdentity), "@STOP@", o.Stop, "@START@", o.Start, "@HEALTH@", quote(o.HealthURL),
		"@WAIT@", fmt.Sprint(int(o.HealthTimeout.Seconds())), "@WAITS@", o.HealthTimeout.String(), "@KEEP@", fmt.Sprint(o.Keep+1),
		"@KEEPN@", fmt.Sprint(o.Keep), "@DEB@", privateDeb, "@UNIT@", privateService, "@TLS@", tls,
	)
	return r.Replace(privateScriptText)
}

const privateScriptText = `#!/bin/sh
# written by control-plane deploy (private edition); runs as root
set -eu
umask 022
D=@D@
TS=@TS@
DATA=@DATA@
DROPIN=@DROPIN@
UNIT=@UNIT@
in_place() { for f in bin/control-plane edition.json license.json vibechat-server.env; do [ -e "$D/$f" ] && echo "$f"; done; return 0; }
state_files() { for f in contour.json agents.json secrets auth instance-id; do [ -e "$DATA/$f" ] && echo "$f"; done; return 0; }
as_server() { runuser -u vibechat -- env VIBECHAT_DATA_DIR="$DATA" "$@"; }
case "$1" in
prepare)
  . @OSREL@
  if [ "${ID:-}" != debian ] || [ "${VERSION_ID:-}" != 13 ]; then
    echo "the vibechat-server package needs Debian 13 (trixie); this server is ${PRETTY_NAME:-unknown}" >&2
    exit 1
  fi
  command -v apt-get >/dev/null || { echo "apt-get not found" >&2; exit 1; }
  mkdir -p "$D/bin" "$D/backups" "$D/incoming"
  chmod 755 "$D"
  chmod 700 "$D/incoming" "$D/backups"
  ;;
stage)
  chmod 755 "$D/incoming/control-plane"
  "$D/incoming/control-plane" version
  [ "$(dpkg-deb --field "$D/incoming/@DEB@" Package)" = vibechat-server ] || { echo "@DEB@ is not the vibechat-server package" >&2; exit 1; }
  echo "package: $(dpkg-deb --field "$D/incoming/@DEB@" Version)"
  if [ -f "$D/incoming/secrets.age" ]; then
    command -v age >/dev/null || { echo "age is not installed on the server" >&2; exit 1; }
    ( umask 077; age -d -i @AGEID@ "$D/incoming/secrets.age" >> "$D/incoming/vibechat-server.env" )
    rm -f "$D/incoming/secrets.age"
  fi
  ;;
swap)
  ( @STOP@ ) || true
  ( cd "$D" && tar -czf "backups/$TS.tar.gz" $(in_place) 2>/dev/null || tar -czf "backups/$TS.tar.gz" --files-from /dev/null )
  if [ -d "$DATA" ]; then ( cd "$DATA" && tar -czf "$D/backups/$TS.state.tar.gz" $(state_files) 2>/dev/null || tar -czf "$D/backups/$TS.state.tar.gz" --files-from /dev/null ); fi
  chmod 600 "$D/backups/$TS".*tar.gz
  in_place > "$D/backups/$TS.files"
  cat "$D/backups/last-deb" 2>/dev/null > "$D/backups/$TS.prevdeb" || : > "$D/backups/$TS.prevdeb"
  echo "$TS" > "$D/backups/last"
  DEBIAN_FRONTEND=noninteractive apt-get install -y --allow-downgrades -o Dpkg::Options::=--force-confold "$D/incoming/@DEB@" </dev/null
  mv "$D/incoming/control-plane" "$D/bin/control-plane"
  mv "$D/incoming/edition.json" "$D/edition.json"
  mv "$D/incoming/vibechat-server.env" "$D/vibechat-server.env"
  chmod 644 "$D/edition.json"
  chmod 600 "$D/vibechat-server.env"
  if [ -f "$D/incoming/license.json" ]; then mv "$D/incoming/license.json" "$D/license.json"; chmod 644 "$D/license.json"; fi
  "$D/bin/control-plane" install --edition "$D/edition.json" --prefix "$D" --env-file "$D/vibechat-server.env" --data-dir "$DATA" --apply --run-as vibechat
  mkdir -p "$DROPIN"
  {
    echo "# written by control-plane deploy"
    echo "[Service]"
    echo "EnvironmentFile=$D/vibechat-server.env"
    if [ @BROWSER@ = 1 ]; then
      echo "Environment=VIBECHAT_ALLOWED_HOSTS=@DOMAIN_RAW@"
      echo "Environment=VIBECHAT_BROWSER_LOGIN=1"
    fi
  } > "$DROPIN/10-vibebuildy-deploy.conf"
  chmod 755 "$DROPIN"
  chmod 644 "$DROPIN/10-vibebuildy-deploy.conf"
  systemctl daemon-reload || true
  if [ ! -s "$DATA/auth/token.sha256" ]; then
    ( umask 077; as_server vibechat-server token new > "$D/first-login-token" 2>/dev/null )
    echo "first install: a sign-in token was written to $D/first-login-token (root only, not shown here): read it once, then delete the file"
  fi
  @START@
  ;;
health)
  U=@HEALTH@
  end=$(( $(date +%s) + @WAIT@ ))
  while :; do
    if command -v curl >/dev/null 2>&1; then out=$(curl -fsS --max-time 5 "$U" 2>/dev/null) || out=""
    elif command -v wget >/dev/null 2>&1; then out=$(wget -qO- -T 5 "$U" 2>/dev/null) || out=""
    else out=""; fi
    case "$out" in *'"seam"'*) echo "healthy: $(printf '%s' "$out" | head -c 160)"; exit 0 ;; esac
    [ "$(date +%s)" -lt "$end" ] || { echo "not healthy after @WAITS@" >&2; exit 1; }
    sleep 1
  done
  ;;
commit)
  cp "$D/incoming/@DEB@" "$D/backups/deb-$TS.deb"
  chmod 600 "$D/backups/deb-$TS.deb"
  echo "deb-$TS.deb" > "$D/backups/last-deb"
  ;;
proxy)
  if ! command -v caddy >/dev/null 2>&1; then
    DEBIAN_FRONTEND=noninteractive apt-get install -y caddy </dev/null
  fi
  CF=@CADDYFILE@
  if [ -e "$CF" ] && ! grep -q '^# managed by control-plane deploy' "$CF"; then
    echo "$CF exists and is not managed by this deploy: not touching it (add a block for @DOMAIN_RAW@ -> 127.0.0.1:18120 yourself, or DEPLOY_TLS=none)" >&2
    exit 1
  fi
  mkdir -p "$(dirname "$CF")"
  {
    echo "# managed by control-plane deploy"
    echo "@DOMAIN_RAW@ {"
    echo "	encode zstd gzip"
    echo "	reverse_proxy 127.0.0.1:18120"
    echo "}"
  } > "$CF"
  chmod 644 "$CF"
  if command -v systemctl >/dev/null 2>&1; then
    systemctl enable caddy >/dev/null 2>&1 || true
    systemctl reload caddy 2>/dev/null || systemctl restart caddy
  fi
  echo "caddy: @DOMAIN_RAW@ -> 127.0.0.1:18120 (certificate on the first request; the A record must point here, ports 80 and 443 open)"
  ;;
rollback)
  ( @STOP@ ) || true
  [ -f "$D/backups/$TS.tar.gz" ] || { echo "no snapshot $TS" >&2; exit 1; }
  prev="$(cat "$D/backups/$TS.prevdeb" 2>/dev/null || true)"
  if [ -n "$prev" ] && [ -f "$D/backups/$prev" ]; then
    DEBIAN_FRONTEND=noninteractive apt-get install -y --allow-downgrades -o Dpkg::Options::=--force-confold "$D/backups/$prev" </dev/null
  fi
  for f in bin/control-plane edition.json license.json vibechat-server.env; do
    grep -qx "$f" "$D/backups/$TS.files" || rm -f "$D/$f"
  done
  tar -C "$D" -xzf "$D/backups/$TS.tar.gz"
  if [ -f "$D/backups/$TS.state.tar.gz" ] && [ -d "$DATA" ]; then
    tar -C "$DATA" -xzf "$D/backups/$TS.state.tar.gz"
    chown -R vibechat:vibechat "$DATA/contour.json" "$DATA/agents.json" "$DATA/secrets" "$DATA/auth" "$DATA/instance-id" 2>/dev/null || true
  fi
  @START@ || true
  ;;
prune)
  rm -rf "$D/incoming"
  ls -1t "$D"/backups/[0-9]*Z.tar.gz 2>/dev/null | tail -n +@KEEP@ | while read -r f; do b="${f%.tar.gz}"; rm -f "$f" "$b.state.tar.gz" "$b.files" "$b.prevdeb"; done
  ls -1t "$D"/backups/deb-*.deb 2>/dev/null | tail -n +@KEEP@ | while read -r f; do rm -f "$f"; done
  ;;
*) echo "unknown phase $1" >&2; exit 2 ;;
esac
`
