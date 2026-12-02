package deploy

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// quote makes s one single-quoted shell word.
func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// script is the server side of a deploy, run by phase (POSIX sh, no dependency besides tar; age only with
// --secrets-age). The snapshot holds the data folder (node_modules excluded) and the files being replaced; a rollback
// extracts it over the install, so the previous binary, edition, license and env file come back with the data.
func (o *Options) script(ts string) string {
	return fmt.Sprintf(`#!/bin/sh
# written by control-plane deploy
set -eu
D=%s
TS=%s
in_place() { for f in bin/control-plane edition.json license.json control-plane.env; do [ -e "$D/$f" ] && echo "$f"; done; return 0; }
case "$1" in
prepare)
  mkdir -p "$D/bin" "$D/data" "$D/backups" "$D/incoming"
  chmod 700 "$D/incoming" "$D/backups"
  ;;
stage)
  chmod 755 "$D/incoming/control-plane"
  "$D/incoming/control-plane" version
  if [ -f "$D/incoming/secrets.age" ]; then
    command -v age >/dev/null || { echo "age is not installed on the server" >&2; exit 1; }
    ( umask 077; age -d -i %s "$D/incoming/secrets.age" >> "$D/incoming/control-plane.env" )
    rm -f "$D/incoming/secrets.age"
  fi
  ;;
swap)
  ( %s ) || true
  ( cd "$D" && tar --exclude=node_modules -czf "backups/$TS.tar.gz" data $(in_place) )
  chmod 600 "$D/backups/$TS.tar.gz"
  echo "$TS" > "$D/backups/last"
  in_place > "$D/backups/$TS.files"
  mv "$D/incoming/control-plane" "$D/bin/control-plane"
  mv "$D/incoming/edition.json" "$D/edition.json"
  mv "$D/incoming/control-plane.env" "$D/control-plane.env"
  if [ -f "$D/incoming/license.json" ]; then mv "$D/incoming/license.json" "$D/license.json"; fi
  %s
  ;;
health)
  U=%s
  end=$(( $(date +%%s) + %d ))
  while :; do
    if command -v curl >/dev/null 2>&1; then out=$(curl -fsS --max-time 5 "$U" 2>/dev/null) || out=""
    elif command -v wget >/dev/null 2>&1; then out=$(wget -qO- -T 5 "$U" 2>/dev/null) || out=""
    else out=$("$D/bin/control-plane" health --url "$U" --timeout 5s 2>/dev/null) || out=""; fi
    case "$out" in *'"ok":true'*) echo "healthy: $out"; exit 0 ;; esac
    [ "$(date +%%s)" -lt "$end" ] || { echo "not healthy after %s" >&2; exit 1; }
    sleep 1
  done
  ;;
rollback)
  ( %s ) || true
  [ -f "$D/backups/$TS.tar.gz" ] || { echo "no snapshot $TS" >&2; exit 1; }
  for f in bin/control-plane edition.json license.json control-plane.env; do
    grep -qx "$f" "$D/backups/$TS.files" || rm -f "$D/$f"
  done
  tar -C "$D" -xzf "$D/backups/$TS.tar.gz"
  if [ -e "$D/bin/control-plane" ]; then %s; fi
  ;;
prune)
  rm -rf "$D/incoming"
  ls -1t "$D"/backups/*.tar.gz 2>/dev/null | tail -n +%d | while read -r f; do rm -f "$f" "${f%%.tar.gz}.files"; done
  ;;
*) echo "unknown phase $1" >&2; exit 2 ;;
esac
`, quote(o.Dir), quote(ts), quote(o.AgeIdentity), o.Stop, o.Start, quote(o.HealthURL), int(o.HealthTimeout.Seconds()), o.HealthTimeout, o.Stop, o.Start, o.Keep+1)
}

func (o *Options) sshArgs(remoteCmd string) []string {
	a := []string{"-p", strconv.Itoa(o.Port), "-o", "BatchMode=yes", "-o", "ConnectTimeout=20", "-o", "ServerAliveInterval=15"}
	if o.SSHKey != "" {
		a = append(a, "-i", o.SSHKey, "-o", "IdentitiesOnly=yes")
	}
	if o.KnownHosts != "" {
		a = append(a, "-o", "UserKnownHostsFile="+o.KnownHosts, "-o", "StrictHostKeyChecking=yes")
	} else {
		a = append(a, "-o", "StrictHostKeyChecking=accept-new")
	}
	return append(a, o.User+"@"+o.Host, remoteCmd)
}

// ssh runs remoteCmd on the server with stdin; the output goes to the log (it never contains secret values: files
// travel on stdin).
func (o *Options) ssh(stdin io.Reader, remoteCmd string) error {
	cmd := exec.Command(sshBin(), o.sshArgs(remoteCmd)...)
	cmd.Stdin = stdin
	var buf bytes.Buffer
	cmd.Stdout = io.MultiWriter(o.Out, &buf)
	cmd.Stderr = io.MultiWriter(o.Out, &buf)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ssh %s@%s: %v", o.User, o.Host, err)
	}
	return nil
}

func sshBin() string {
	if b := os.Getenv("DEPLOY_SSH"); b != "" {
		return b
	}
	return "ssh"
}

func (o *Options) upload(data []byte, remote string, private bool) error {
	cmd := "cat > " + quote(remote)
	if private {
		cmd = "umask 077; " + cmd
	}
	return o.ssh(bytes.NewReader(data), cmd)
}

func (o *Options) phase(name string) error {
	o.logf("server: %s", name)
	return o.ssh(nil, "sh "+quote(o.Dir+"/deploy.sh")+" "+name)
}

func (o *Options) remote(bin, ed, lic, envFile []byte, ver string) error {
	ts := o.Now().UTC().Format("20060102T150405Z")
	in := o.Dir + "/incoming/"
	o.logf("server: %s@%s:%d, %s", o.User, o.Host, o.Port, o.Dir)
	if err := o.ssh(nil, "mkdir -p "+quote(o.Dir)); err != nil {
		return err
	}
	if err := o.upload([]byte(o.script(ts)), o.Dir+"/deploy.sh", true); err != nil {
		return err
	}
	if err := o.phase("prepare"); err != nil {
		return err
	}
	o.logf("server: upload")
	if err := o.upload(bin, in+"control-plane", true); err != nil {
		return err
	}
	if err := o.upload(ed, in+"edition.json", false); err != nil {
		return err
	}
	if lic != nil {
		if err := o.upload(lic, in+"license.json", false); err != nil {
			return err
		}
	}
	if err := o.upload(envFile, in+"control-plane.env", true); err != nil {
		return err
	}
	if o.SecretsAge != "" {
		raw, err := os.ReadFile(o.SecretsAge)
		if err != nil {
			return err
		}
		if err := o.upload(raw, in+"secrets.age", true); err != nil {
			return err
		}
	}
	if err := o.phase("stage"); err != nil {
		return fmt.Errorf("staging failed, nothing changed on the server: %w", err)
	}
	swapErr := o.phase("swap")
	healthErr := swapErr
	if swapErr == nil {
		healthErr = o.phase("health")
	}
	if healthErr != nil {
		o.logf("deploy failed (%v): rolling back to snapshot %s", healthErr, ts)
		if err := o.phase("rollback"); err != nil {
			return fmt.Errorf("deploy failed and the ROLLBACK FAILED too (%v): snapshot %s/backups/%s.tar.gz", err, o.Dir, ts)
		}
		if err := o.phase("health"); err != nil {
			o.logf("warning: after the rollback the previous version is not healthy either (first install?)")
		}
		_ = o.phase("prune")
		return fmt.Errorf("deploy of %s failed, rolled back to the previous version: %v", ver, healthErr)
	}
	_ = o.phase("prune")
	o.logf("deployed %s to %s: healthy", ver, o.Host)
	return nil
}
