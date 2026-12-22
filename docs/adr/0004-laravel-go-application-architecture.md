# ADR-0004: Laravel Go Application Architecture and Contract-First Refactor

- **Status:** Accepted
- **Date:** 2026-12-22
- **Repository:** `buildytech/control-plane`
- **Supersedes / Extends:** [ADR-0003](0003-entity-schema-and-laravel-go-storage.md)

## Context

Following ADR-0003, `buildytech/control-plane` removed PocketBase and adopted Entity v3 (`urn:smarty-cab:entity:3`) with pure-Go SQLite storage (`modernc.org/sqlite`). However, the HTTP server and CLI remained wired as a custom `net/http.Server` wrapper inside `cmd/control-plane/main.go`, without the standardized Laravel Go (`go.laravel.com`) application lifecycle, router, middleware stack, migration runner, or console command surface used across the BuildYtech / FastyGo ecosystem (e.g., `fastygo/laravel-starter`).

Additionally, `buildytech/control-plane` needed to match the contract-first engineering standards established in `buildytech/factory`: an OpenAPI 3.1 specification, automated contract validation in CI, and strict English documentation with zero Cyrillic outside explicit UI localization files.

## Decision

1. **Adopt `go.laravel.com v0.2.0` (`github.com/laravel/go-framework`) as the application framework:**
   - `bootstrap/app.go` constructs the `laravel.App` container with `sqlite.Driver`, `migrations.All`, `commands.All`, `middleware.SecurityHeaders{}`, and Control Plane's bare route table.
   - `config/config.go` centralizes typed `CP_*` configuration loading and bridges `CP_DATA` / `CP_HTTP` into Laravel Go's `DATABASE_URL`, `DB_CONNECTION`, `APP_KEY`, `SERVER_HOST`, and `SERVER_PORT`.
   - `routes/routes.go` declares all Control Plane HTTP surfaces (`/gw/*`, `/_cp/hooks/*`, `/_cp/api/*`, `/p/*`, `/_cp/*`, and the `factory-server` fallback proxy) on `go.laravel.com/routing.Router`, using `Router.Handle` and `web.WrapHandler` so HMAC-signed webhook bodies and streaming reverse proxies remain untouched.
   - `database/migrations/` projects the embedded `entity/control-plane.entity.json` (`urn:smarty-cab:entity:3`, 20 collections) through `store.ApplyEntityDDL`, sharing a single source of truth with `store.Open`.
   - `commands/commands.go` registers `entity:fingerprint`, `entity:ddl`, and `entity:bind` on the Laravel Go console alongside built-in `migrate` and `route:list`.

2. **Preserve all existing HTTP and CLI contracts:**
   - Every existing `/_cp/*`, `/gw/*`, `/p/*`, and fallback proxy route behaves identically, including loopback enforcement on `/gw/*` and Same-Origin CSRF enforcement on `POST /_cp/*`.
   - All existing operational CLI commands (`serve`, `install`, `invite`, `approve`, `grant`, `admin login-link`, `edge`, `license`, `edition`, `deploy`, `update`, `health`, `version`) remain intact.
   - Legacy PocketBase-era field naming (`Server.app`) is cleaned up to `Server.store`.

3. **Match `buildytech/factory` contract-first and CI standards:**
   - Add `spec/openapi.yaml` (OpenAPI 3.1.0) covering all Control Plane API and webhook routes.
   - Add `scripts/validate-contracts.sh` and `.github/workflows/ci.yml` enforcing `go build`, `go vet`, `go test -count=1 -race ./...`, Draft 2020-12 JSON Schema validation, OpenAPI 3.1 validation, Entity v3 validation, zero Cyrillic outside UI localization directories, and zero PocketBase references.

## Consequences

- **Positive:** Unified Laravel Go + Entity v3 stack across Control Plane and starters; built-in security headers, graceful shutdown, migration runner, and schema drift checks (`entity:bind`); public `go.laravel.com v0.2.0` dependency works cleanly in GitHub Actions CI without private registry credentials; downward-only isolation from `buildytech/factory` is preserved.
- **Trade-offs:** `middleware.TrustHosts{}` is explicitly removed from the global stack because Control Plane serves multiple hostnames simultaneously (loopback `127.0.0.1` for `/gw/*`, public `appDomain` for `/_cp/*`, published site hosts for `/p/*`, and edge test stands), while loopback and Same-Origin guards continue to enforce host boundaries per surface.
