// control-plane: the SaaS control plane of VibeChat editions (ADR 0003 in buildytech/vibechat-desktop). One binary:
//
//	control-plane serve                 run the control plane (PocketBase inside); configuration from CP_* variables
//	control-plane install --edition F   check an edition.json and lay out the files of an install (env, systemd unit)
//	control-plane invite new [--approved] [note]  make an invite code (printed once; only its hash is stored);
//	                                    --approved: the account skips manual review
//	control-plane approve <email>       approve a user's application (manual moderation)
//	control-plane admin login-link <email>  one-time emergency sign-in link (10 minutes), audited
//	control-plane grant <email> <n>     operator credit grant (tests, goodwill), recorded in the ledger
//	control-plane edge --listen A --stand name=label@addr[/home] ...  several stands behind one public test host
//	control-plane license keygen|issue|verify  signed license files (ADR 0004)
//	control-plane edition check [--license F] F | edition migrate [--write] F  compatibility table with hints; schema upgrades
//	control-plane deploy [flags]        deploy over SSH from a Git checkout (CI): verify, upload, snapshot, restart, health, rollback (SaaS control plane, or a private edition's vibechat-server package)
//	control-plane update check --current vX.Y.Z [--channel stable|edge]  is there a newer release
//	control-plane health --url U        wait until the control plane is healthy
//	control-plane version
//
// Environment of serve: CP_EDITION (edition.json, required), CP_HTTP (127.0.0.1:8090), CP_DATA (./cp-data),
// CP_PUBLIC_URL (https://<appDomain>), CP_DRIVER (process|incus), CP_SERVER_BIN (factory-server), CP_PI_DIR,
// CP_PI_NODE, CP_SLUG_PREFIX, CP_LICENSE (license.json; without a valid one: base mode), CP_MASTER_KEY, CP_INCUS_IMAGE, CP_INCUS_PROFILE, CP_SUPERUSER_EMAIL/CP_SUPERUSER_PASSWORD (optional),
// CP_GITHUB_APP_ID, CP_GITHUB_APP_PRIVATE_KEY / CP_GITHUB_APP_PRIVATE_KEY_FILE, CP_GITHUB_WEBHOOK_SECRET,
// CP_GITLAB_WEBHOOK_SECRET, CP_GITHUB_API_BASE (optional forge integrations),
// CP_SIGNAL_WEBHOOK_SECRET, CP_SIGNAL_MIN_SEVERITY (optional agnostic signal intake),
// CP_TELEMETRY_SINK (none|jsonl|webhook|otlp-http), CP_TELEMETRY_URL, CP_TELEMETRY_SECRET, CP_TELEMETRY_PATH (optional telemetry),
// the provider keys named by the edition's keyEnv, and the payment gateway's keys in live mode.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"

	"github.com/buildytech/control-plane/internal/cells"
	"github.com/buildytech/control-plane/internal/deploy"
	"github.com/buildytech/control-plane/internal/edge"
	"github.com/buildytech/control-plane/internal/edition"
	"github.com/buildytech/control-plane/internal/install"
	"github.com/buildytech/control-plane/internal/ledger"
	"github.com/buildytech/control-plane/internal/license"
	"github.com/buildytech/control-plane/internal/secretbox"
	"github.com/buildytech/control-plane/internal/store"
	"github.com/buildytech/control-plane/internal/web"
)

var version = "dev"

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func main() {
	args := os.Args[1:]
	cmd := "serve"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve()
	case "install":
		err = install.Main(args, os.Stdout)
	case "invite", "approve", "grant":
		err = admin(cmd, args)
	case "admin":
		if len(args) > 0 && args[0] == "login-link" {
			err = admin("login-link", args[1:])
		} else {
			err = errors.New("usage: control-plane admin login-link <email>")
		}
	case "edge":
		err = runEdge(args)
	case "license":
		err = licenseCmd(args)
	case "edition":
		err = editionCmd(args)
	case "deploy":
		err = deploy.Main(args, os.Stdout)
	case "update":
		err = deploy.UpdateMain(args, os.Stdout)
	case "health":
		err = deploy.HealthMain(args, os.Stdout)
	case "version", "--version":
		fmt.Println("control-plane", version)
	default:
		err = fmt.Errorf("unknown command %q (serve, install, invite, approve, grant, admin, edge, license, edition, deploy, update, health, version)", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "control-plane:", err)
		os.Exit(1)
	}
}

func dataDir() string {
	d, _ := filepath.Abs(env("CP_DATA", "cp-data"))
	return d
}

// secret is the control plane's HMAC key (sessions, gateway tokens), created once (0600).
func secret(dir string) ([]byte, error) {
	f := filepath.Join(dir, "secret")
	if b, err := os.ReadFile(f); err == nil && len(b) >= 32 {
		return b, nil
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return b, os.WriteFile(f, b, 0o600)
}

func newApp(dir string) *pocketbase.PocketBase {
	return pocketbase.NewWithConfig(pocketbase.Config{DefaultDataDir: filepath.Join(dir, "pb"), HideStartBanner: true})
}

func serve() error {
	ed, err := edition.Load(env("CP_EDITION", ""))
	if err != nil {
		return err
	}
	if !ed.SaaS() {
		return fmt.Errorf("edition %s is %s: a private edition runs vibechat-server alone (vibechat-server edition apply)", ed.Edition, ed.Profile)
	}
	dir := dataDir()
	sec, err := secret(dir)
	if err != nil {
		return err
	}
	mk, derived, err := secretbox.Key(os.Getenv("CP_MASTER_KEY"), sec)
	if err != nil {
		return err
	}
	if derived {
		log.Printf("CP_MASTER_KEY is not set: database secrets are encrypted with a key derived from %s (set CP_MASTER_KEY to keep the key apart from the data)", filepath.Join(dir, "secret"))
	}
	lic := license.Resolve(os.Getenv("CP_LICENSE"), ed.Branding.AppDomain, releasedAt())
	if !lic.Base {
		// The compatibility table decides whether the license fits the edition (tier, host); a mismatch is base mode.
		if ps := edition.Check(ed, &edition.LicenseFacts{Tier: lic.Tier, Host: lic.Host}); len(ps) > 0 {
			lic = license.BaseMode(ps.Err().Error())
		}
	}
	if lic.Base {
		log.Printf("license: BASE MODE (%s): one user, no paid content or updates", lic.Reason)
	} else {
		test := ""
		if lic.Test {
			test = ", TEST key"
		}
		log.Printf("license: %s, users %s, cursorSdk %s, features %v, updates until %s%s", lic.Tier, users(lic.MaxUsers), lic.CursorSdk, lic.Features, lic.UpdatesUntil.Format("2006-01-02"), test)
	}
	listen := env("CP_HTTP", "127.0.0.1:8090")
	public := env("CP_PUBLIC_URL", "https://"+ed.Branding.AppDomain)
	var drv cells.Driver
	switch env("CP_DRIVER", "process") {
	case "process":
		drv = &cells.Process{Root: filepath.Join(dir, "cells"), Server: env("CP_SERVER_BIN", "factory-server")}
	case "incus":
		drv = &cells.Incus{Image: env("CP_INCUS_IMAGE", "factory-cell"), Profile: env("CP_INCUS_PROFILE", "factory")}
	default:
		return fmt.Errorf("CP_DRIVER: process or incus")
	}
	app := newApp(dir)
	var srv *web.Server
	app.OnServe().BindFunc(func(se *core.ServeEvent) error {
		if err := store.Ensure(se.App); err != nil {
			return err
		}
		if err := store.UpsertSuperuser(se.App, os.Getenv("CP_SUPERUSER_EMAIL"), os.Getenv("CP_SUPERUSER_PASSWORD")); err != nil {
			return err
		}
		// No request log: the access log would keep IP addresses and paths of every user.
		s := se.App.Settings()
		s.Logs.MaxDays = 0
		_ = se.App.Save(s)
		srv, err = web.New(se.App, web.Config{Edition: ed, Secret: sec, Listen: listen, PublicURL: strings.TrimRight(public, "/"), DataDir: dir,
			Driver: drv, PiNode: os.Getenv("CP_PI_NODE"), PiDir: os.Getenv("CP_PI_DIR"), SlugPrefix: env("CP_SLUG_PREFIX", ed.Contour), Getenv: os.Getenv, License: lic, MasterKey: mk})
		if err != nil {
			return err
		}
		if err := srv.SealSecrets(); err != nil {
			return err
		}
		if drv.Name() == "process" {
			srv.MarkAllSleeping()
		}
		srv.Register(se)
		go srv.Background(context.Background())
		log.Printf("control-plane %s: edition %s (%s), %s, public %s, driver %s", version, ed.Edition, ed.Profile, listen, public, drv.Name())
		return se.Next()
	})
	app.OnTerminate().BindFunc(func(e *core.TerminateEvent) error {
		if srv != nil {
			srv.ShutdownDelivery()
		}
		if p, ok := drv.(*cells.Process); ok {
			p.StopAll()
		}
		return e.Next()
	})
	if p, ok := drv.(*cells.Process); ok { // cells are child processes: stop them with the control plane
		go func() {
			c := make(chan os.Signal, 1)
			signal.Notify(c, syscall.SIGINT, syscall.SIGTERM)
			<-c
			if srv != nil {
				srv.ShutdownDelivery()
			}
			p.StopAll()
			os.Exit(0)
		}()
	}
	os.Args = []string{os.Args[0], "serve", "--http", listen}
	return app.Start()
}

func admin(cmd string, args []string) error {
	app := newApp(dataDir())
	if err := app.Bootstrap(); err != nil {
		return err
	}
	if err := store.Ensure(app); err != nil {
		return err
	}
	switch cmd {
	case "invite":
		if len(args) < 1 || args[0] != "new" {
			return errors.New("usage: control-plane invite new [--approved] [note]")
		}
		approved := len(args) > 1 && args[1] == "--approved"
		if approved {
			args = append(args[:1], args[2:]...)
		}
		b := make([]byte, 9)
		_, _ = rand.Read(b)
		code := fmt.Sprintf("%x-%x-%x", b[:3], b[3:6], b[6:])
		col, err := app.FindCollectionByNameOrId(store.Invites)
		if err != nil {
			return err
		}
		r := core.NewRecord(col)
		r.Set("code_hash", web.HashInvite(code))
		r.Set("note", strings.Join(args[1:], " "))
		r.Set("used_by", "")
		r.Set("approved", approved)
		if err := app.Save(r); err != nil {
			return err
		}
		fmt.Println(code)
	case "login-link":
		if len(args) != 1 {
			return errors.New("usage: control-plane admin login-link <email>")
		}
		path, err := web.NewLoginLink(app, args[0])
		if err != nil {
			return err
		}
		base := os.Getenv("CP_PUBLIC_URL")
		if base == "" {
			if ed, err := edition.Load(os.Getenv("CP_EDITION")); err == nil && ed.Branding != nil {
				base = "https://" + ed.Branding.AppDomain
			}
		}
		fmt.Printf("%s%s\n(one-time, valid %s; written to the audit log)\n", strings.TrimRight(base, "/"), path, web.LoginLinkTTL)
	case "approve":
		if len(args) != 1 {
			return errors.New("usage: control-plane approve <email>")
		}
		if err := web.Approve(app, args[0]); err != nil {
			return err
		}
		fmt.Println("approved", args[0])
	case "grant":
		if len(args) != 2 {
			return errors.New("usage: control-plane grant <email> <credits>")
		}
		n, err := strconv.ParseInt(args[1], 10, 64)
		if err != nil || n <= 0 {
			return errors.New("credits: a positive number")
		}
		u, err := app.FindAuthRecordByEmail(store.Users, args[0])
		if err != nil {
			return fmt.Errorf("no user %s", args[0])
		}
		ms, err := app.FindRecordsByFilter(store.Members, "user = {:u} && role = 'owner'", "", 1, 0, map[string]any{"u": u.Id})
		if err != nil || len(ms) == 0 {
			return errors.New("the user owns no workspace")
		}
		ws := ms[0].GetString("workspace")
		if err := ledger.Add(app, ws, ledger.KindGrant, n, "grant:"+strconv.FormatInt(time.Now().UnixNano(), 36), "operator grant"); err != nil {
			return err
		}
		store.AuditLog(app, ws, "operator", "credits.grant", args[1])
		fmt.Println("granted", n, "credits to", args[0])
	}
	return nil
}

type standFlags []edge.Stand

func (s *standFlags) String() string { return "" }

// Set parses name=label@addr[/home].
func (s *standFlags) Set(v string) error {
	name, rest, ok := strings.Cut(v, "=")
	label, addr, ok2 := strings.Cut(rest, "@")
	if !ok || !ok2 || name == "" || strings.Contains(name, "-") {
		return errors.New("--stand name=label@host:port[/home] (name without '-')")
	}
	home := "/"
	if i := strings.IndexByte(addr, '/'); i >= 0 {
		addr, home = addr[:i], addr[i:]
	}
	*s = append(*s, edge.Stand{Name: name, Label: label, Addr: addr, Home: home})
	return nil
}

type mountFlags []edge.Mount

func (m *mountFlags) String() string { return "" }

func (m *mountFlags) Set(v string) error {
	p, addr, ok := strings.Cut(v, "=")
	if !ok || !strings.HasPrefix(p, "/") || addr == "" {
		return errors.New("--mount /prefix=host:port")
	}
	*m = append(*m, edge.Mount{Prefix: strings.TrimRight(p, "/"), Addr: addr})
	return nil
}

func runEdge(args []string) error {
	fs := flag.NewFlagSet("edge", flag.ContinueOnError)
	listen := fs.String("listen", "127.0.0.1:8080", "address")
	var stands standFlags
	fs.Var(&stands, "stand", "name=label@host:port[/home] (repeat)")
	var mounts mountFlags
	fs.Var(&mounts, "mount", "/prefix=host:port: serve a path prefix from a backend, prefix stripped (repeat)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if len(stands) == 0 {
		return errors.New("no --stand")
	}
	e := &edge.Edge{Cookie: "edge_stand", Stands: map[string]edge.Stand{}, Mounts: mounts}
	for _, s := range stands {
		e.Stands[s.Name] = s
	}
	srv := &http.Server{Addr: *listen, Handler: e, ReadHeaderTimeout: 30 * time.Second}
	go func() {
		c := make(chan os.Signal, 1)
		signal.Notify(c, syscall.SIGINT, syscall.SIGTERM)
		<-c
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()
	log.Printf("edge on %s: %d stands", *listen, len(stands))
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
