// control-plane: the Control Plane for Agentic SDLC (Laravel Go + Entity v3).
//
// Commands:
//
//	control-plane serve                          run the Control Plane HTTP server on Laravel Go + Entity v3 SQLite
//	control-plane migrate [--force]              run Laravel Go Entity v3 database migrations
//	control-plane entity:fingerprint             print the canonical Entity v3 schema fingerprint
//	control-plane entity:ddl                     print the deterministic Entity v3 SQLite DDL
//	control-plane entity:bind                    verify live SQLite schema conformance against Entity v3
//	control-plane route:list                     print all registered Laravel Go HTTP routes
//	control-plane install --edition F            validate an edition.json and generate install artifacts (env, systemd unit)
//	control-plane invite new [--approved] [note] generate an invite code (printed once; only SHA-256 hash is stored)
//	control-plane approve <email>                approve a user's workspace application
//	control-plane admin login-link <email>       issue a one-time audited emergency sign-in link (10m TTL)
//	control-plane grant <email> <n>              grant operator credits recorded in the append-only ledger
//	control-plane edge --listen A --stand ...    multiplex test stands behind one public edge host
//	control-plane license keygen|issue|verify    manage Ed25519-signed license files
//	control-plane edition check|migrate          validate edition compatibility and migrate edition schemas
//	control-plane deploy [flags]                 deploy over SSH from a Git checkout with health checks and rollback
//	control-plane update check                   check for newer releases on stable or edge channels
//	control-plane health --url U                 wait until a Control Plane instance reports healthy
//	control-plane version                        print binary version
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
	"strconv"
	"strings"
	"syscall"
	"time"

	"go.laravel.com/console"

	"github.com/buildytech/control-plane/bootstrap"
	cpconfig "github.com/buildytech/control-plane/config"
	"github.com/buildytech/control-plane/internal/cells"
	"github.com/buildytech/control-plane/internal/deploy"
	"github.com/buildytech/control-plane/internal/edge"
	"github.com/buildytech/control-plane/internal/edition"
	"github.com/buildytech/control-plane/internal/install"
	"github.com/buildytech/control-plane/internal/ledger"
	"github.com/buildytech/control-plane/internal/store"
	"github.com/buildytech/control-plane/internal/web"
)

var version = "dev"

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
	case "migrate", "migrate:status", "entity:fingerprint", "entity:ddl", "entity:bind", "route:list":
		err = runLaravelConsole(cmd, args)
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
		err = fmt.Errorf("unknown command %q (serve, migrate, entity:fingerprint, entity:ddl, entity:bind, route:list, install, invite, approve, grant, admin, edge, license, edition, deploy, update, health, version)", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "control-plane:", err)
		os.Exit(1)
	}
}

func runLaravelConsole(cmd string, args []string) error {
	if err := cpconfig.PrepareLaravelEnv(cpconfig.DataDir(), ""); err != nil {
		return err
	}
	app, err := bootstrap.NewConsole()
	if err != nil {
		return err
	}
	defer func() { _ = app.Close() }()
	callArgs := append([]string{cmd}, args...)
	return app.Call(context.Background(), console.New(os.Stdin, os.Stdout, os.Stderr), callArgs...)
}

func serve() error {
	rt, err := cpconfig.LoadRuntime(releasedAt())
	if err != nil {
		return err
	}
	if rt.License.Base {
		log.Printf("license: BASE MODE (%s): single user, no paid content or updates", rt.License.Reason)
	} else {
		test := ""
		if rt.License.Test {
			test = ", TEST key"
		}
		log.Printf("license: %s, users %s, cursorSdk %s, features %v, updates until %s%s",
			rt.License.Tier, users(rt.License.MaxUsers), rt.License.CursorSdk, rt.License.Features, rt.License.UpdatesUntil.Format("2006-01-02"), test)
	}

	st, err := cpconfig.OpenStore(rt.DataDir)
	if err != nil {
		return err
	}
	defer st.Close()

	if err := st.UpsertSuperuser(os.Getenv("CP_SUPERUSER_EMAIL"), os.Getenv("CP_SUPERUSER_PASSWORD")); err != nil {
		return err
	}

	srv, err := web.New(st, web.Config{
		Edition:    rt.Edition,
		Secret:     rt.Secret,
		Listen:     rt.Listen,
		PublicURL:  rt.PublicURL,
		DataDir:    rt.DataDir,
		Driver:     rt.Driver,
		PiNode:     rt.PiNode,
		PiDir:      rt.PiDir,
		SlugPrefix: rt.SlugPrefix,
		Getenv:     os.Getenv,
		License:    rt.License,
		MasterKey:  rt.MasterKey,
	})
	if err != nil {
		return err
	}
	if err := srv.SealSecrets(); err != nil {
		return err
	}
	if rt.Driver.Name() == "process" {
		srv.MarkAllSleeping()
	}

	app, err := bootstrap.New(srv)
	if err != nil {
		return err
	}
	defer func() { _ = app.Close() }()

	bgCtx, bgCancel := context.WithCancel(context.Background())
	defer bgCancel()
	go srv.Background(bgCtx)

	defer func() {
		bgCancel()
		srv.ShutdownDelivery()
		if p, ok := rt.Driver.(*cells.Process); ok {
			p.StopAll()
		}
	}()

	log.Printf("control-plane %s (laravel-go): edition %s (%s), %s, public %s, driver %s, entity %s",
		version, rt.Edition.Edition, rt.Edition.Profile, rt.Listen, rt.PublicURL, rt.Driver.Name(), st.Entity().Fingerprint)
	return app.Serve(context.Background(), rt.Listen)
}

func admin(cmd string, args []string) error {
	st, err := cpconfig.OpenStore(cpconfig.DataDir())
	if err != nil {
		return err
	}
	defer st.Close()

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
		r := st.NewRecord(store.Invites)
		r.Set("code_hash", web.HashInvite(code))
		r.Set("note", strings.Join(args[1:], " "))
		r.Set("used_by", "")
		r.Set("approved", approved)
		if err := st.Save(r); err != nil {
			return err
		}
		fmt.Println(code)
	case "login-link":
		if len(args) != 1 {
			return errors.New("usage: control-plane admin login-link <email>")
		}
		path, err := web.NewLoginLink(st, args[0])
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
		if err := web.Approve(st, args[0]); err != nil {
			return err
		}
		fmt.Println("approved", args[0])
	case "grant":
		if len(args) != 2 {
			return errors.New("usage: control-plane grant <email> <credits>")
		}
		n, err := strconv.ParseInt(args[1], 10, 64)
		if err != nil || n <= 0 {
			return errors.New("credits must be a positive integer")
		}
		u, err := st.FindUserByEmail(args[0])
		if err != nil {
			return fmt.Errorf("no user %s", args[0])
		}
		ms, err := st.FindMany(store.Members, "user = ? AND role = 'owner'", "", 1, 0, u.ID)
		if err != nil || len(ms) == 0 {
			return errors.New("the user owns no workspace")
		}
		ws := ms[0].GetString("workspace")
		if err := ledger.Add(st, ws, ledger.KindGrant, n, "grant:"+strconv.FormatInt(time.Now().UnixNano(), 36), "operator grant"); err != nil {
			return err
		}
		store.AuditLog(st, ws, "operator", "credits.grant", args[1])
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
