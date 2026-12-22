# BuildYtech Control Plane

Control Plane is the governance, orchestration, identity, billing, and gateway plane for full-cycle Agentic SDLC. Built on **Laravel Go** (`go.laravel.com v0.2.0`) and **Entity v3** (`urn:smarty-cab:entity:3`) with pure-Go SQLite storage, it supervises isolated [FactorY](https://github.com/buildytech/factory) Execution Plane cells and enforces mandatory human approval gates before any production merge or deployment.

## Position in the Architecture

| Plane | Repository | Responsibility |
| --- | --- | --- |
| **Control Plane** | [buildytech/control-plane](https://github.com/buildytech/control-plane) (this repository) | Identity (local auth, OIDC, invite codes, emergency login links), workspace RBAC, append-only credit ledger, payment webhooks (YooKassa, Robokassa), encrypted secrets (`secretbox`), loopback-only metered LLM/MCP gateway (`/gw/*`), signed Forge & operational signal webhooks, Delivery Line orchestration with mandatory human approval gates, read-only MCP context provider registry, and FactorY cell lifecycle management. |
| **Execution Plane** | [buildytech/factory](https://github.com/buildytech/factory) | Pure, headless Agentic SDLC runtime (`factory-server`): isolated sandboxes, coding & verification agents, automated quality gates, Forge CI check ingestion, and declarative toolchains. Remains 100% blind to Control Plane. |
| **Thin Clients** | [buildytech/vibechat-desktop](https://github.com/buildytech/vibechat-desktop), CLIs, web/mobile UIs | Equal consumers of the language-neutral HTTP/SSE and MCP contracts. |
| **Content & Website Builder** | [buildytech/chat](https://github.com/buildytech/chat) | Separate CMS, visual editor, and exportable Svelte UI8Kit product. |

Dependency direction is strictly **downward-only**: Control Plane provisions, wakes, and calls FactorY cells over `/v1/*` with scoped `FACTORY_GW_KEY` tokens. FactorY never imports Control Plane packages or reads Control Plane storage.

## Application Architecture (Laravel Go + Entity v3)

Control Plane follows the idiomatic **Laravel Go** (`go.laravel.com`) application layout paired with an embedded **Entity v3** schema:

```text
.
├── bootstrap/                  # Laravel Go application container, global middleware (SecurityHeaders), wiring
├── cmd/control-plane/          # Single binary entrypoint (HTTP server, Laravel console, operator CLI)
├── commands/                   # Laravel Go console commands (entity:fingerprint, entity:ddl, entity:bind)
├── config/                     # Typed CP_* runtime config loader and Laravel Go env bridge
├── database/migrations/        # Deterministic Laravel Go migrations projecting Entity v3 SQLite DDL
├── docs/adr/                   # Architecture Decision Records (ADR-0002, ADR-0003, ADR-0004)
├── entity/                     # Single source of truth: control-plane.entity.json (urn:smarty-cab:entity:3, 20 collections)
├── internal/
│   ├── auth/                   # Session cookies (HMAC-SHA256) and OIDC client flows
│   ├── billing/                # Payment gateway adapters (YooKassa, Robokassa, test checkout)
│   ├── cells/                  # FactorY cell drivers (local process and Incus containers)
│   ├── contextreg/             # Agnostic read-only MCP context provider registry
│   ├── delivery/               # Delivery Line state machine & mandatory human approval policy
│   ├── deploy/                 # SSH release deployment with snapshots, health checks, and rollback
│   ├── edge/                   # Multi-stand reverse proxy for test environments
│   ├── edition/                # Edition manifest schema, compatibility matrix, and migrations
│   ├── forge/                  # GitHub App RS256 auth, signed GitHub/GitLab/GitVerse webhooks, CI checks API
│   ├── gateway/                # Loopback-only metered LLM/MCP provider proxy (/gw/*)
│   ├── install/                # Edition-driven systemd & environment installer
│   ├── ledger/                 # Append-only workspace credit ledger
│   ├── license/                # Ed25519-signed license generation and verification
│   ├── secretbox/              # Authenticated encryption for database-stored secrets
│   ├── signals/                # Agnostic operational signal intake (SignalAdapter -> SignalEnvelope)
│   ├── store/                  # Entity v3 DDL projector, SQLite store, and live schema drift binder
│   ├── telemetry/              # Neutral lifecycle event sink (none, jsonl, webhook, otlp-http)
│   └── web/                    # HTTP handlers, account UI, webhooks, REST APIs, cell reverse proxy
├── routes/                     # Declarative Laravel Go route table (go.laravel.com/routing)
├── schemas/                    # Draft 2020-12 JSON Schemas for edition and license manifests
├── scripts/                    # Contract/policy validator (validate-contracts.sh) and installer scripts
└── spec/                       # Language-neutral contracts: openapi.yaml + Draft 2020-12 JSON Schemas
```

## Core Capabilities

- **Delivery Lines with Human Approval Gates**: Event-driven pipeline (`Intake -> Spec -> Plan -> Code -> Verify -> awaiting_approval`) triggered by Forge webhooks, operational signals, or API calls. Autonomous production merge or deployment is forbidden by policy; runs pause in `awaiting_approval` until an authorized human approves via `POST /_cp/api/delivery/runs/{id}/approve`.
- **Signed Forge Integrations**: GitHub App RS256 JWT minting with cached short-lived installation tokens, HMAC-SHA256 verified GitHub webhooks (`POST /_cp/hooks/github`), token-verified GitLab/GitVerse webhooks (`POST /_cp/hooks/gitlab`) with idempotent persistence, and live CI check inspection (`GET /_cp/api/forge/checks`).
- **Agnostic Plugin Layers**:
  - **Operational Signals** (`internal/signals`): Plug-in `SignalAdapter` registry normalizing external alerts (generic HMAC webhook, Sentry/GlitchTip, Prometheus/Alertmanager, Uptime Kuma) into `SignalEnvelope` (`spec/signal-envelope.schema.json`).
  - **Read-Only Org Context** (`internal/contextreg`): Workspace-scoped registry of read-only MCP servers with explicit egress host allowlists and tool filters (`spec/context-provider.schema.json`).
  - **Neutral Telemetry** (`internal/telemetry`): Pluggable lifecycle event sinks (`none`, `jsonl`, `webhook`, `otlp-http`) emitting `TelemetryEvent` (`spec/telemetry-event.schema.json`).
- **Entity v3 Storage & Drift Detection**: All 20 collections are defined declaratively in `entity/control-plane.entity.json` (`urn:smarty-cab:entity:3`) and projected deterministically into pure-Go SQLite (`modernc.org/sqlite`) via Laravel Go migrations, with live schema verification via `control-plane entity:bind`.
- **Loopback-Only Metered Gateway**: Execution Plane cells never hold raw upstream API keys; they call `/gw/{provider}/{path}` on loopback using short-lived `FACTORY_GW_KEY` tokens metered against the workspace credit ledger.

## Language-Neutral Contracts (`spec/` & `schemas/`)

- [`spec/openapi.yaml`](spec/openapi.yaml): OpenAPI 3.1.0 specification for health, webhooks, Forge API, Delivery Line runs & approvals, operational signals, context providers, and the loopback provider gateway.
- [`spec/signal-envelope.schema.json`](spec/signal-envelope.schema.json): Draft 2020-12 JSON Schema for normalized operational signals.
- [`spec/context-provider.schema.json`](spec/context-provider.schema.json): Draft 2020-12 JSON Schema for read-only MCP context providers.
- [`spec/telemetry-event.schema.json`](spec/telemetry-event.schema.json): Draft 2020-12 JSON Schema for neutral lifecycle telemetry events.
- [`schemas/edition.schema.json`](schemas/edition.schema.json) & [`schemas/license.schema.json`](schemas/license.schema.json): Draft 2020-12 JSON Schemas for edition and Ed25519 license manifests.
- [`entity/control-plane.entity.json`](entity/control-plane.entity.json): Entity v3 (`urn:smarty-cab:entity:3`) data model (20 collections).

## Quickstart

### Build & Run Locally

```bash
# Build the single binary
make build

# Inspect Entity v3 schema fingerprint and DDL
./control-plane entity:fingerprint
./control-plane entity:ddl

# Run Laravel Go Entity v3 migrations and verify zero schema drift
CP_DATA=./cp-data ./control-plane migrate --force
CP_DATA=./cp-data ./control-plane entity:bind

# Start the Control Plane server
CP_EDITION=./examples/saas-eu.edition.json \
CP_DATA=./cp-data \
CP_HTTP=127.0.0.1:8090 \
./control-plane serve

# Verify health
curl http://127.0.0.1:8090/_cp/healthz
```

### Key Environment Variables

| Variable | Description | Default |
| --- | --- | --- |
| `CP_EDITION` | Path to `edition.json` manifest (required for `serve`) | — |
| `CP_HTTP` | HTTP listen address | `127.0.0.1:8090` |
| `CP_DATA` | Data directory for SQLite database, secrets, cells, and published sites | `./cp-data` |
| `CP_PUBLIC_URL` | Public base URL for OIDC redirects and links | `https://<appDomain>` |
| `CP_DRIVER` | Execution Plane cell driver (`process` or `incus`) | `process` |
| `CP_SERVER_BIN` | Execution Plane binary path for `process` driver | `factory-server` |
| `CP_MASTER_KEY` | Master key for encrypting database secrets (`secretbox`) | derived from `CP_DATA/secret` |
| `CP_LICENSE` | Path to Ed25519-signed `license.json` (base mode if omitted) | — |
| `CP_GITHUB_APP_ID` | GitHub App ID for RS256 installation token minting | — |
| `CP_GITHUB_WEBHOOK_SECRET` | HMAC-SHA256 secret for `POST /_cp/hooks/github` | — |
| `CP_GITLAB_WEBHOOK_SECRET` | Secret token for `POST /_cp/hooks/gitlab` | — |
| `CP_SIGNAL_WEBHOOK_SECRET` | HMAC secret for `POST /_cp/hooks/signals/{adapter}` | — |
| `CP_TELEMETRY_SINK` | Telemetry sink (`none`, `jsonl`, `webhook`, `otlp-http`) | `none` |

## Verification & CI

Run all local verification gates:

```bash
go build ./...
go vet ./...
go test -count=1 -race ./...
bash scripts/validate-contracts.sh
```

CI (`.github/workflows/ci.yml`) runs on every push to `main` and on `workflow_dispatch`, executing `go build`, `go vet`, `go test -count=1 -race ./...`, and `scripts/validate-contracts.sh` (Draft 2020-12 JSON Schema validation, OpenAPI 3.1 validation, Entity v3 validation, zero-Cyrillic policy check outside UI localization files, and zero-PocketBase check).

## Architecture Decision Records

- [`docs/adr/0002-agnostic-plugin-contracts-and-layer-isolation.md`](docs/adr/0002-agnostic-plugin-contracts-and-layer-isolation.md): Agnostic plugin contracts (`SignalEnvelope`, `ContextProvider`, `TelemetryEvent`) and downward-only Control Plane -> Execution Plane isolation.
- [`docs/adr/0003-entity-schema-and-laravel-go-storage.md`](docs/adr/0003-entity-schema-and-laravel-go-storage.md): Replacement of PocketBase with Entity v3 (`urn:smarty-cab:entity:3`) and pure-Go SQLite storage.
- [`docs/adr/0004-laravel-go-application-architecture.md`](docs/adr/0004-laravel-go-application-architecture.md): Full migration onto the Laravel Go (`go.laravel.com v0.2.0`) application scaffold, router, migrations, console commands, and FactorY-grade contract validation.

## License

Apache License 2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).
