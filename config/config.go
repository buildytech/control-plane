// Package config loads typed Control Plane runtime configuration from CP_* environment variables
// and bridges database, security key, and server settings into the Laravel Go application container.
package config

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/buildytech/control-plane/internal/cells"
	"github.com/buildytech/control-plane/internal/edition"
	"github.com/buildytech/control-plane/internal/license"
	"github.com/buildytech/control-plane/internal/secretbox"
	"github.com/buildytech/control-plane/internal/store"
)

// Runtime holds resolved Control Plane settings for the HTTP server and cell orchestrator.
type Runtime struct {
	Edition    *edition.Edition
	License    license.Effective
	DataDir    string
	DBPath     string
	Listen     string
	PublicURL  string
	Secret     []byte
	MasterKey  []byte
	Driver     cells.Driver
	PiNode     string
	PiDir      string
	SlugPrefix string
}

// Env returns the environment variable value or def when unset/empty.
func Env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// DataDir returns the absolute Control Plane data directory (CP_DATA, default ./cp-data).
func DataDir() string {
	d, _ := filepath.Abs(Env("CP_DATA", "cp-data"))
	return d
}

// DBPath returns the SQLite database path inside dir.
func DBPath(dir string) string {
	return filepath.Join(dir, "control-plane.db")
}

// OpenStore opens the Entity v3 SQLite database in dir.
func OpenStore(dir string) (*store.Store, error) {
	return store.Open(DBPath(dir))
}

// EnsureSecret loads or generates the 32-byte HMAC signing secret in dir/secret (0600).
func EnsureSecret(dir string) ([]byte, error) {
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

// PrepareLaravelEnv populates default Laravel Go environment variables (DATABASE_URL, DB_CONNECTION,
// APP_KEY, SERVER_HOST, SERVER_PORT) from Control Plane's data directory and listen address.
func PrepareLaravelEnv(dir, listen string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}
	dbFile := DBPath(dir)
	if os.Getenv("DATABASE_URL") == "" {
		if _, err := os.Stat(dbFile); err != nil {
			f, err := os.OpenFile(dbFile, os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				return fmt.Errorf("init sqlite file: %w", err)
			}
			_ = f.Close()
		}
		_ = os.Setenv("DB_CONNECTION", "sqlite")
		_ = os.Setenv("DATABASE_URL", "sqlite://"+dbFile)
	}
	if os.Getenv("APP_KEY") == "" {
		sec, err := EnsureSecret(dir)
		if err != nil {
			return fmt.Errorf("ensure app key: %w", err)
		}
		_ = os.Setenv("APP_KEY", "base64:"+base64.StdEncoding.EncodeToString(sec[:32]))
	}
	if os.Getenv("APP_ENV") == "" {
		_ = os.Setenv("APP_ENV", "production")
	}
	if listen != "" {
		if host, port, err := net.SplitHostPort(listen); err == nil {
			if host != "" && os.Getenv("SERVER_HOST") == "" {
				_ = os.Setenv("SERVER_HOST", host)
			}
			if port != "" && port != "0" && os.Getenv("SERVER_PORT") == "" {
				_ = os.Setenv("SERVER_PORT", port)
			}
		}
	}
	return nil
}

// LoadRuntime validates the edition, license, encryption keys, and cell driver from CP_* env vars.
func LoadRuntime(releasedAt time.Time) (*Runtime, error) {
	ed, err := edition.Load(Env("CP_EDITION", ""))
	if err != nil {
		return nil, err
	}
	if !ed.SaaS() {
		return nil, fmt.Errorf("edition %s is %s: a private edition runs factory-server standalone", ed.Edition, ed.Profile)
	}
	dir := DataDir()
	sec, err := EnsureSecret(dir)
	if err != nil {
		return nil, err
	}
	mk, derived, err := secretbox.Key(os.Getenv("CP_MASTER_KEY"), sec)
	if err != nil {
		return nil, err
	}
	if derived {
		log.Printf("CP_MASTER_KEY is not set: database secrets are encrypted with a key derived from %s (set CP_MASTER_KEY to separate key material from data)", filepath.Join(dir, "secret"))
	}
	lic := license.Resolve(os.Getenv("CP_LICENSE"), ed.Branding.AppDomain, releasedAt)
	if !lic.Base {
		if ps := edition.Check(ed, &edition.LicenseFacts{Tier: lic.Tier, Host: lic.Host}); len(ps) > 0 {
			lic = license.BaseMode(ps.Err().Error())
		}
	}
	listen := Env("CP_HTTP", "127.0.0.1:8090")
	public := strings.TrimRight(Env("CP_PUBLIC_URL", "https://"+ed.Branding.AppDomain), "/")

	var drv cells.Driver
	switch Env("CP_DRIVER", "process") {
	case "process":
		drv = &cells.Process{Root: filepath.Join(dir, "cells"), Server: Env("CP_SERVER_BIN", "factory-server")}
	case "incus":
		drv = &cells.Incus{Image: Env("CP_INCUS_IMAGE", "factory-cell"), Profile: Env("CP_INCUS_PROFILE", "factory")}
	default:
		return nil, fmt.Errorf("CP_DRIVER must be process or incus")
	}

	if err := PrepareLaravelEnv(dir, listen); err != nil {
		return nil, err
	}

	return &Runtime{
		Edition:    ed,
		License:    lic,
		DataDir:    dir,
		DBPath:     DBPath(dir),
		Listen:     listen,
		PublicURL:  public,
		Secret:     sec,
		MasterKey:  mk,
		Driver:     drv,
		PiNode:     os.Getenv("CP_PI_NODE"),
		PiDir:      os.Getenv("CP_PI_DIR"),
		SlugPrefix: Env("CP_SLUG_PREFIX", ed.Contour),
	}, nil
}
