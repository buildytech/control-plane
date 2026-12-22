// Package install lays out a control plane install from an edition.json (the configurator's output): it checks the
// edition (fail-closed), copies it, and writes the environment file (names only, no values) and the systemd unit.
// It never asks for or prints a secret: the operator fills the key values in the env file.
package install

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/buildytech/control-plane/internal/edition"
)

// Main is `control-plane install --edition F [--prefix DIR] [--driver incus|process] [--bin DIR]`.
func Main(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	edf := fs.String("edition", "", "edition.json from the configurator")
	prefix := fs.String("prefix", "/opt/vibebuildy", "install folder (edition, env file, data)")
	driver := fs.String("driver", "incus", "cell driver: incus (production) or process (one box, tests)")
	bin := fs.String("bin", "/usr/local/bin", "where control-plane and factory-server are installed")
	apply := fs.Bool("apply", false, "private editions: run vibechat-server edition apply and store the Cursor key (vibechat-server set-key)")
	serverBin := fs.String("server-bin", "vibechat-server", "private editions: the vibechat-server executable")
	dataDir := fs.String("data-dir", "", "private editions: the vibechat-server data folder (default: the server's own)")
	runAs := fs.String("run-as", "", "private editions: run the server commands as this user (root installs: vibechat)")
	srvEnv := fs.String("env-file", "", "private editions: the server env file holding the Cursor key (default <prefix>/vibechat-server.env)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *edf == "" {
		return errors.New("--edition is required")
	}
	ed, err := edition.Load(*edf)
	if err != nil {
		return err
	}
	if !ed.SaaS() {
		return Private(PrivateOptions{Edition: ed, EditionFile: *edf, Prefix: *prefix, ServerBin: *serverBin, DataDir: *dataDir,
			EnvFile: *srvEnv, RunAs: *runAs, Apply: *apply, Out: out})
	}
	if *driver != "incus" && *driver != "process" {
		return errors.New("--driver: incus or process")
	}
	abs, err := filepath.Abs(*prefix)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(abs, "data"), 0o750); err != nil {
		return err
	}
	raw, err := os.ReadFile(*edf)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(abs, "edition.json"), raw, 0o644); err != nil {
		return err
	}
	envFile := filepath.Join(abs, "control-plane.env")
	if _, err := os.Stat(envFile); err == nil {
		envFile += ".new" // never overwrite the operator's filled file
	}
	if err := os.WriteFile(envFile, []byte(EnvFile(ed, abs, *driver, *bin)), 0o600); err != nil {
		return err
	}
	unit := filepath.Join(abs, "control-plane.service")
	if err := os.WriteFile(unit, []byte(Unit(abs, *bin)), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(out, "edition %s (%s) checked.\nwrote %s, %s, %s\n", ed.Edition, ed.Profile, filepath.Join(abs, "edition.json"), envFile, unit)
	fmt.Fprintln(out, "next:")
	fmt.Fprintf(out, "  1. fill the empty values in %s (provider keys%s)\n", envFile, map[bool]string{true: ", payment keys", false: ""}[ed.Billing != nil && ed.Billing.Mode == "live"])
	fmt.Fprintf(out, "  2. sudo cp %s /etc/systemd/system/ && sudo systemctl enable --now control-plane\n", unit)
	fmt.Fprintf(out, "  3. point https://%s at 127.0.0.1:8090 (TLS reverse proxy), then: control-plane invite new\n", ed.Branding.AppDomain)
	return nil
}

// EnvFile is the environment file of an install: names and non-secret values; secrets are left empty.
func EnvFile(ed *edition.Edition, prefix, driver, bin string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# control-plane environment for edition %s (%s). Fill the empty values; never commit this file.\n", ed.Edition, ed.Profile)
	fmt.Fprintf(&b, "CP_EDITION=%s\nCP_DATA=%s\nCP_HTTP=127.0.0.1:8090\nCP_PUBLIC_URL=https://%s\nCP_DRIVER=%s\nCP_SERVER_BIN=%s\n",
		filepath.Join(prefix, "edition.json"), filepath.Join(prefix, "data"), ed.Branding.AppDomain, driver, filepath.Join(bin, "factory-server"))
	b.WriteString("\n# model providers (the gateway's keys; cells never see them)\n")
	seen := map[string]bool{}
	for _, p := range ed.Providers {
		if !seen[p.KeyEnv] {
			seen[p.KeyEnv] = true
			fmt.Fprintf(&b, "%s=\n", p.KeyEnv)
		}
	}
	if k := ed.CursorSDKKey(); k != "" {
		fmt.Fprintf(&b, "\n# Cursor SDK (the cursor-sdk-bridge process receives the key as %s)\n%s=\n", k, k)
	}
	if ed.Billing != nil {
		fmt.Fprintf(&b, "\n# payments: %s, mode %s\n", ed.Billing.Gateway, ed.Billing.Mode)
		switch ed.Billing.Gateway {
		case "yookassa":
			b.WriteString("CP_YOOKASSA_SHOP_ID=\nCP_YOOKASSA_SECRET_KEY=\n")
		case "robokassa":
			b.WriteString("CP_ROBOKASSA_LOGIN=\nCP_ROBOKASSA_PASSWORD1=\nCP_ROBOKASSA_PASSWORD2=\nCP_ROBOKASSA_TEST=1\n")
		}
	}
	fmt.Fprintf(&b, "\n# license (ADR 0004): without a valid one the control plane runs in base mode (one user)\nCP_LICENSE=%s\n", filepath.Join(prefix, "license.json"))
	b.WriteString("# encrypts login provider client secrets in the database: 32 random bytes, base64 (openssl rand -base64 32)\nCP_MASTER_KEY=\n")
	b.WriteString("\n# optional: forge integrations (GitHub App auth, signed webhooks, Forge CI checks)\nCP_GITHUB_APP_ID=\nCP_GITHUB_APP_PRIVATE_KEY_FILE=\nCP_GITHUB_WEBHOOK_SECRET=\nCP_GITLAB_WEBHOOK_SECRET=\nCP_GITHUB_API_BASE=\n")
	b.WriteString("\n# optional: vendor-agnostic signal intake and neutral telemetry sink (ADR-0002)\nCP_SIGNAL_WEBHOOK_SECRET=\nCP_SIGNAL_MIN_SEVERITY=high\nCP_TELEMETRY_SINK=none\nCP_TELEMETRY_URL=\nCP_TELEMETRY_SECRET=\nCP_TELEMETRY_PATH=\n")
	b.WriteString("\n# optional: the first PocketBase superuser (operators, on the machine only)\nCP_SUPERUSER_EMAIL=\nCP_SUPERUSER_PASSWORD=\n")
	return b.String()
}

// SecretNames are the environment variables of an edition that hold secrets (deploy carries their values from CI).
// A private edition has no control plane, billing or database: only the Cursor key (when cursor-sdk is a runtime) and
// the providers' keys.
func SecretNames(ed *edition.Edition) []string {
	var out []string
	seen := map[string]bool{}
	add := func(n string) {
		if n != "" && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	if !ed.SaaS() {
		add(ed.CursorSDKKey())
		for _, p := range ed.Providers {
			add(p.KeyEnv)
		}
		return out
	}
	for _, p := range ed.Providers {
		add(p.KeyEnv)
	}
	add(ed.CursorSDKKey())
	if ed.Billing != nil {
		switch ed.Billing.Gateway {
		case "yookassa":
			add("CP_YOOKASSA_SHOP_ID")
			add("CP_YOOKASSA_SECRET_KEY")
		case "robokassa":
			add("CP_ROBOKASSA_LOGIN")
			add("CP_ROBOKASSA_PASSWORD1")
			add("CP_ROBOKASSA_PASSWORD2")
		}
	}
	add("CP_MASTER_KEY")
	add("CP_SUPERUSER_EMAIL")
	add("CP_SUPERUSER_PASSWORD")
	return out
}

// Unit is the systemd unit.
func Unit(prefix, bin string) string {
	return fmt.Sprintf(`[Unit]
Description=VibeBuildy control plane
After=network-online.target
Wants=network-online.target

[Service]
EnvironmentFile=%s
ExecStart=%s serve
User=vibebuildy
Restart=on-failure
NoNewPrivileges=true
ProtectSystem=strict
ReadWritePaths=%s
PrivateTmp=true

[Install]
WantedBy=multi-user.target
`, filepath.Join(prefix, "control-plane.env"), filepath.Join(bin, "control-plane"), filepath.Join(prefix, "data"))
}
