# ADR-0003: Entity v3 Schema and SQLite Storage (Laravel Go Conventions)

- **Status:** Accepted
- **Date:** 2026-12-22
- **Scope:** `buildytech/control-plane` (`entity/`, `internal/store/`, `internal/ledger/`, `internal/web/`, `cmd/control-plane/`)

## Context

Earlier revisions of `buildytech/control-plane` embedded PocketBase (`github.com/pocketbase/pocketbase` and `github.com/pocketbase/dbx`) for persistence, collection definitions, and HTTP serving.

Across the BuildY / SmartyCab platform, PocketBase schemas have been retired in favor of:
1. **Entity v3 (`urn:smarty-cab:entity:3`)** — a portable, language-neutral JSON data model specification (`smarty-cab/entity`) where a single `.entity.json` document defines collections, fields, relationships, uniqueness invariants, and SQLite/PostgreSQL DDL projections.
2. **Laravel Go / standard `net/http` + SQLite (`modernc.org/sqlite`)** — direct, self-contained Go services without an embedded third-party BaaS runtime.

## Decision

1. **Single source of truth in `entity/control-plane.entity.json`**:
   - All 20 Control Plane collections (`users`, `workspaces`, `members`, `cells`, `projects`, `ledger`, `payments`, `inbox`, `usage`, `audit`, `invites`, `applications`, `identities`, `oidcClients`, `loginLinks`, `forgeEvents`, `forgeBindings`, `deliveryRuns`, `signals`, `contextProviders`) are declared in `entity/control-plane.entity.json` conforming to `urn:smarty-cab:entity:3`.
   - The schema is embedded into the Go binary via `entity/embed.go` and validated against `smarty-cab/entity`'s reference validator (`tools/entity.py`).
2. **Entity-driven SQLite storage (`internal/store`)**:
   - `internal/store/entity.go` parses the embedded Entity v3 model and projects idempotent SQLite DDL (`CREATE TABLE IF NOT EXISTS`, foreign keys with `ON DELETE CASCADE`, `CHECK` constraints, `UNIQUE` and secondary indexes, and the `_entity_meta` metadata table storing the model version and fingerprint).
   - `internal/store/store.go` uses pure-Go `modernc.org/sqlite` (`database/sql`), ULID primary keys (`idStrategy: "ulid"`), `golang.org/x/crypto/bcrypt` password hashing, parameterized SQL queries, and explicit transactions (`RunInTransaction`).
3. **Standard `net/http` server**:
   - `cmd/control-plane` serves `internal/web.Server` directly on `net/http.Server` with graceful `SIGINT`/`SIGTERM` shutdown.
   - All PocketBase imports (`github.com/pocketbase/*`) are removed from `go.mod`, `go.sum`, and all `.go` files.
4. **Zero impact on lower layers and contracts**:
   - Every HTTP route (`/_cp/*`, `/_cp/hooks/*`, `/_cp/api/*`, `/gw/*`, `/p/*`), auth/session flow (`auth.kind: "local"` and `"oidc"`), pure-stdlib domain package (`internal/forge`, `internal/delivery`, `internal/signals`, `internal/contextreg`, `internal/telemetry`), and Execution Plane boundary (`buildytech/factory` `/v1/*`) is preserved unchanged.
   - `buildytech/factory` is not modified and remains completely unaware of `control-plane`.

## Consequences

- **Pros:** Portable, schema-validated data model shared across Go and Rust tooling; smaller dependency graph (no PocketBase runtime or admin surface); deterministic SQLite DDL with foreign-key enforcement; clean separation between schema (`entity/`), storage (`internal/store/`), and domain logic.
- **Trade-offs:** Existing deployments migrating from legacy PocketBase SQLite files (`pb/data.db`) start fresh or export/import data into `control-plane.db`, and `edition.json` files using built-in email/password auth specify `"auth": {"kind": "local"}`.

## Follow-Up

The full Laravel Go (`go.laravel.com v0.2.0`) application scaffold, router, migrations, and console commands are completed in [ADR-0004](0004-laravel-go-application-architecture.md).
