// Package bootstrap wires the Laravel Go application container, middleware stack,
// Entity v3 SQLite migrations, console commands, and Control Plane HTTP routes.
package bootstrap

import (
	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/middleware"
	"go.laravel.com/routing"

	"github.com/buildytech/control-plane/commands"
	"github.com/buildytech/control-plane/database/migrations"
	cpweb "github.com/buildytech/control-plane/internal/web"
	"github.com/buildytech/control-plane/routes"
)

// Options builds the Laravel Go application options for Control Plane.
// When srv is nil (console-only mode), HTTP routes are omitted while migrations and commands remain active.
func Options(srv *cpweb.Server) laravel.Options {
	return laravel.Options{
		Routes: laravel.Routes{
			APIPrefix: "",
			Bare: func(r *routing.Router, _ *config.Config) {
				routes.Register(r, srv)
			},
		},
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			// Control Plane serves loopback (/gw/), public appDomain (/_cp/, /p/), and edge stand hosts.
			m.Global.Remove(middleware.TrustHosts{})
			m.Global.Prepend(middleware.SecurityHeaders{})
		},
		Drivers:    []db.Driver{sqlite.Driver},
		Migrations: migrations.All,
		Commands:   commands.All,
		Configure: func(cfg *config.Config, _ *config.Env) {
			// Use DATABASE_URL directly without requiring a named connection override.
			cfg.Database.Default = ""
		},
	}
}

// New constructs a full Laravel Go application serving Control Plane HTTP routes.
func New(srv *cpweb.Server) (*laravel.App, error) {
	return laravel.New(Options(srv))
}

// NewConsole constructs a console-only Laravel Go application for migrations and Entity v3 CLI commands.
func NewConsole() (*laravel.App, error) {
	return laravel.New(Options(nil))
}
