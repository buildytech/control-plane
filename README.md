# control-plane

The SaaS control plane of VibeChat editions: one Go binary backed by an Entity v3 (`urn:smarty-cab:entity:3`) SQLite store. It implements
[ADR 0003 "Editions"](https://github.com/buildytech/vibechat-desktop/blob/main/docs/adr/0003-editions.md) and is measured
against the pilot [SLOs](https://github.com/buildytech/vibechat-desktop/blob/main/docs/slo.md).

One client, many hosts: every workspace gets its own **cell**, a standalone `factory-server` Execution Plane instance
(`/v1/*` HTTP/SSE and MCP contract, isolated agent sandboxes, verification harness). The control plane decides who may
reach which cell, injects the cell's Bearer host token on the loopback hop, holds the money and
the provider keys, and meters usage. Editions are described by an `edition.json` made in the
[configurator](https://buildytech.github.io/configurator/). The JSON Schemas of `edition.json` and `license.json` are
published here in [`schemas/`](schemas/) (the one source; the configurator vendors a pinned copy), and the rules a
schema cannot express are one compatibility table, `internal/edition/compat.go` ([ADR 0004](https://github.com/buildytech/vibechat-desktop/blob/main/docs/adr/0004-licenses-security-deploy.md)).

```mermaid
flowchart LR
  B[Browser] -->|https| CP[control-plane]
  CP -->|/_cp: accounts, credits, payments, projects| DB[(Entity v3 SQLite)]
  CP -->|proxy, Bearer host token (/v1/*)| C1[cell: factory-server]
  CP -->|proxy (/v1/*)| C2[cell: factory-server]
  C1 -->|/gw/provider/v1, per-cell token| GW[gateway in control-plane]
  C2 --> GW
  GW -->|operator key, metering| P[(GigaChat, Yandex, OpenRouter, xAI)]
  PAY[YooKassa / Robokassa] -->|webhook| CP
```

## What is in it

| Part | Package | Notes |
| --- | --- | --- |
| Edition loader | `internal/edition`, `schemas/` | JSON Schema plus the compatibility table (profile x license tier, license host, RU contour, Cursor in SaaS, Sber GigaChat (`providers[].gigachat.scope`, private profiles only, key `VIBECHAT_GIGACHAT_AUTH_KEY`); every rule has an id, an error and a hint), `security: basic|hardware|max`, `edition migrate`; fail-closed rules (RU contour: Pi and RU providers only, data in RU, YooKassa in RUB; EU: Robokassa). |
| Sign-in | `internal/auth`, `internal/web` | `local` adapter (email and password, invite code, consent) and `oidc` adapter (any issuer in `auth.issuers[]`, client registered by RFC 7591 dynamic registration, PKCE, nonce). |
| Moderation | `internal/web` | Invite-only sign-up, questionnaire, manual approval (`control-plane approve`), pre-approved invites. |
| Workspaces, members, projects | `internal/web`, `internal/store` | Projects are created from the edition's templates inside the cell; plan limits (projects, members, sleep) from `plans[].limits`. |
| Credits ledger | `internal/ledger` | Append-only, unique ref per entry: a replayed webhook or usage record never counts twice. |
| Billing port | `internal/billing` | YooKassa (RUB, 54-FZ receipt) and Robokassa (currency, signatures). `mode: fake` sends the gateway's own webhook format from a local test checkout; `live` needs the keys in the environment. |
| Provider gateway | `internal/gateway` | Cells reach providers only through `/gw/<provider>/v1` (loopback, per-cell HMAC token). Balance precheck (402), usage metering from the provider's `usage` (stream too), credits from `models[].price` or measurement mode (no price: recorded, charged 0), loop guard (the same tool call 8 times in a row stops the run). |
| Cells | `internal/cells` | `Driver` port: `process` (one box, tests) and `incus` (one container per cell; command construction only, not run yet). Wake on demand, sleep after the plan's idle time, wake time recorded (SLO). |
| Publishing | `internal/web` | Vite projects build into a static site at `/p/<slug>/` (approved workspaces only). |
| Installer | `internal/install`, `scripts/install.sh` | Checks an `edition.json`, writes the env file (names only, no secrets) and the systemd unit; `install.sh` verifies the release binary against `SHA256SUMS`. |
| Edge (tests) | `internal/edge` | Several stands behind one public test domain: a cookie picks the stand, `/p/<stand>-<id>/` routes by slug. |
| Test issuer | `cmd/testissuer` | TEST ONLY OpenID Connect issuer with dynamic registration. |
| License | `internal/license`, `schemas/license.schema.json` | Ed25519-signed `license.json` (tier regular or extended, host, updates period, purchase id only), verified offline with embedded keys; missing, invalid or foreign: base mode (works, one user, no paid content). `maxUsers` is enforced at sign-up. |
| Deploy | `internal/deploy`, `templates/saas-template` | `control-plane deploy`: Git and CI are the control plane of an extended install (ADR 0004). |
| Secrets at rest | `internal/secretbox` | Login provider client secrets encrypted (AES-256-GCM) with `CP_MASTER_KEY`. |
| Legal | `internal/web/legal.go` | TEMPLATE texts, clearly marked, until a lawyer reviews them. |

## Run

```sh
go build -o control-plane ./cmd/control-plane
export CP_EDITION=./edition.json CP_DATA=./cp-data CP_HTTP=127.0.0.1:8090 CP_PUBLIC_URL=https://app.example.ru
export CP_DRIVER=process CP_SERVER_BIN=/usr/local/bin/factory-server CP_PI_DIR=/opt/pi
export VIBECHAT_CLOUDRU_KEY=...   # the provider keys named by the edition's keyEnv
./control-plane serve
./control-plane invite new            # one invite code (only its hash is stored)
./control-plane approve user@example.ru
```

A production install: `sh install.sh --edition ./edition.json` (downloads the release binary, checks its sha256, writes
`/opt/vibebuildy/{edition.json,control-plane.env,control-plane.service}`).

Private editions (private-server, private-browser) run `vibechat-server` alone, with no control plane. For them
`install.sh` also installs the `vibechat-server` package (Debian 13, amd64; the `.deb` carries the `cursor-sdk-bridge` and
the sandbox helper next to the binary) and runs `control-plane install --apply`: it applies the edition
(`vibechat-server edition apply`: every runtime of the edition plus the default) and moves the Cursor key out of the
server env file: a `CURSOR_API_KEY=` value in `PREFIX/vibechat-server.env` (or in the job's environment) is stored into the
server's secrets file with `vibechat-server set-key` (over stdin; never in argv, logs or output) and removed from the env
file. The running server does not read `CURSOR_API_KEY` from its environment. The owner picks the agents in Studio
Settings > Agents.

Routes on the public host: `/_cp/` account UI, `/_cp/hooks/<gateway>` payment webhooks, `/_cp/healthz`, `/p/<slug>/`
published sites, everything else proxied to the signed-in user's own cell. `/gw/` and
`/api/` answer only on the machine itself.

## Licenses (ADR 0004)

| Tier | Profiles | Users | Cursor SDK |
| --- | --- | --- | --- |
| `regular` | private-server, private-browser | 1 (the owner) | the owner's own key |
| `extended` | saas-ru, saas-eu (and private) | unlimited | each tenant's own key (byok; planned in the cells) |

```sh
control-plane license keygen --id KEY-ID --out key.json         # private key 0600, never in a repository
control-plane license issue --tier extended --host app.example.ru --days 365 --licensee PURCHASE-ID --key key.json --out license.json
control-plane license verify --edition edition.json license.json
control-plane edition check --license license.json edition.json  # the compatibility table, with hints
control-plane edition migrate --write edition.json               # upgrade schemaVersion (and old names)
```

The server reads `CP_LICENSE`. The binary embeds only the key `TEST-2026-1` (test stands, never sold): the production
public key is added before the first sale. A version released after the license's `updatesUntil` runs in base mode;
the version you have keeps running.

Emergency access when a login provider is broken: `control-plane admin login-link owner@example.ru` on the server
prints a one-time link (10 minutes, audited).

## Deploy from Git

[`templates/saas-template`](templates/saas-template) is the template repository
([buildytech/saas-template](https://github.com/buildytech/saas-template)): `edition.json`, `VERSION`, `deploy.env`,
`allowed_signers` and two thin workflows (`deploy`, `check-update`). `control-plane deploy` does the work:

1. checks the edition (schema, compatibility table) and the license;
2. with `security` hardware or max: the last commit of `edition.json` must be signed by a key in `allowed_signers`;
3. downloads the release (or `--from DIR`), verifies `SHA256SUMS`, refuses a release newer than the license's updates;
4. over SSH (stdin only, no secrets in argv): binary, edition, license, env file (0600; `--secrets-age` decrypts an
   age file on the server);
5. stops the service, snapshots `data/` and the replaced files to `backups/`, swaps, starts, checks health;
6. on failure restores the snapshot and the previous files, starts again and fails the job. `--dry-run` prints the plan.

`control-plane update check --current vX.Y.Z --channel stable|edge` reports a newer release.

### Deploy a private edition

The same command deploys a private edition (`private-server`, `private-browser`): there is no control plane, so what
goes to the server is the `vibechat-server` package (the `.deb` of
[buildytech/vibechat-desktop](https://github.com/buildytech/vibechat-desktop/releases), checked against its `SHA256SUMS`;
it carries the `cursor-sdk-bridge`), the control-plane binary (it runs `install --apply` there), `edition.json`,
`license.json` and an env file. Tenants, billing and `CP_MASTER_KEY` do not exist for it. The server must be Debian 13
(trixie), amd64; the SSH user is root or has passwordless `sudo` (the package is installed with apt-get and the unit
is restarted).

On the server, as root: stop the service, snapshot the settings and secrets (`contour.json`, `agents.json`, `secrets/`,
`auth/`; never the projects) and the replaced files, `apt-get install` the package, run
`control-plane install --apply` (the edition into the contour; `CURSOR_API_KEY` into the secrets file and out of the env
file), write a systemd drop-in (`EnvironmentFile`, and for `private-browser` the allowed host and the sign-in form), start,
check `/runtime/v1/host/hello`, and roll back (previous package, files and settings) on failure. On the first install a
sign-in token is written to `<dir>/first-login-token` (root only, never printed): read it once, sign in, delete the file.
For `private-browser` Caddy is installed and serves your domain with automatic TLS to `127.0.0.1:18120` (`--tls none` or
`DEPLOY_TLS=none`: your own proxy; an existing `Caddyfile` that this deploy did not write is never overwritten). The A
record must point at the server, ports 80 and 443 must be open.

| Secret (environment of the job) | Needed when |
| --- | --- |
| `VPS_HOST`, `VPS_USER`, `SSH_KEY` (file), `VPS_KNOWN_HOSTS` (file, recommended) | always (without a host: dry run) |
| `LICENSE_FILE` (license.json) | recommended: without it the edition runs in base mode; the license's host must match `branding.appDomain` |
| `CURSOR_API_KEY` | `cursor-sdk` in `runtimes`; optional (the owner can set it in Settings > Models and keys; when the secret is set, every deploy stores it again) |
| each `providers[].keyEnv` | `pi` in `runtimes` (a provider without its key stays off) |

Options: `--server-version vX.Y.Z|latest` (`DEPLOY_SERVER_VERSION`; the package release), `--version` (the control-plane
release), `--tls caddy|none`, `--dir`, `--keep`; `DEPLOY_STOP`, `DEPLOY_START` and `DEPLOY_HEALTH_URL` are SaaS settings
(a private edition refuses them when they name the control plane). `--dry-run` checks the edition, the license, downloads
and verifies both releases and prints the plan without touching the server.

## Forge integrations (GitHub App, Webhooks, CI Checks)

The control plane includes built-in, stdlib-only code forge integrations (`internal/forge`):

- **GitHub App authentication**: RS256 JWT signing from a PKCS#1 or PKCS#8 RSA private key (`CP_GITHUB_APP_ID` + `CP_GITHUB_APP_PRIVATE_KEY_FILE` or `CP_GITHUB_APP_PRIVATE_KEY`), exchanging JWTs for short-lived, scope-narrowed installation access tokens with thread-safe in-memory caching and automatic refresh before expiry.
- **Signed Webhook intake**:
  - `POST /_cp/hooks/github` — verifies `X-Hub-Signature-256` (HMAC-SHA256, constant-time) with `CP_GITHUB_WEBHOOK_SECRET`, normalizes SDLC events (`issues`, `pull_request`, `pull_request_review`, `pull_request_review_comment`, `issue_comment`, `check_run`, `check_suite`, `workflow_run`), and deduplicates deliveries by `(provider, delivery_id)` in the Entity v3 `forge_events` collection (fail-closed `503` if unconfigured, `401` on invalid signature, `200` on duplicate delivery, `202` on accepted new event).
  - `POST /_cp/hooks/gitlab` — verifies GitLab and GitVerse webhooks via `X-Gitlab-Token` / `X-GitVerse-Token` or HMAC-SHA256 signature headers using `CP_GITLAB_WEBHOOK_SECRET`.
- **Authenticated Control Plane Forge API**:
  - `GET /_cp/api/forge/events` — lists recent normalized webhook events (filterable by `repo`, `provider`, `event_type`, `limit`).
  - `GET /_cp/api/forge/checks?owner=...&repo=...&ref=...&installation_id=...` — queries live GitHub Check Runs and Commit Statuses using a scoped GitHub App installation token and returns a normalized `ChecksSummary` (`passed` | `failed` | `pending` | `unknown`).
- Optional `CP_GITHUB_API_BASE` overrides the GitHub REST API base URL (for GitHub Enterprise Server or local testing).


## Delivery Line orchestrator

Signed Forge webhook events persisted in `forge_events` automatically feed the Delivery Line orchestrator (`internal/delivery`):

- **Repository bindings (`forge_bindings`)**: map `repo_full_name` to a tenant `workspace`, optional `cell_workspace_id`, and per-repository automation flags (`enabled`, `auto_ci_fix`, `auto_pr_review`, `auto_issue_intake`).
- **Trigger policy**:
  - `ci_autofix`: failing `check_run`, `check_suite`, `workflow_run`, `pipeline`, or `job` conclusions (`failure`, `timed_out`, `action_required`, `failed`).
  - `pr_review_fix`: `pull_request_review` with `changes_requested`, or PR comments mentioning `@factory` / `/factory` (bot senders are suppressed to avoid bot loops).
  - `issue_intake`: `issues` events with `opened` or `labeled` (`factory` / `agent`) when `auto_issue_intake` is enabled.
- **Stages and mandatory human approval gate (`delivery_runs`)**:
  - Automated runs progress through `intake` → `code` → `verify` → `awaiting_approval` by waking the workspace's `factory-server` cell and calling `POST /v1/workspaces`, `POST /v1/workspaces/{id}/sessions`, `POST /v1/workspaces/{id}/sessions/{sid}/messages`, and `POST /v1/workspaces/{id}/verifications`.
  - Automated runs **never** self-approve, merge, or deploy to production; they stop at `awaiting_approval` until a signed-in workspace member explicitly approves (`approved`) or cancels (`canceled`).
- **Authenticated Delivery API**:
  - `GET /_cp/api/delivery/bindings` & `POST /_cp/api/delivery/bindings` — list or upsert repository-to-workspace bindings.
  - `GET /_cp/api/delivery/runs` — list delivery runs for the signed-in user's workspaces (filterable by `repo`, `stage`, `limit`).
  - `POST /_cp/api/delivery/runs/{id}/approve` — human approval gate (`awaiting_approval` → `approved`, audited).
  - `POST /_cp/api/delivery/runs/{id}/cancel` — cancel a non-terminal run (`→ canceled`, audited).

## Agnostic Plugin Contracts (ADR-0002)

Dependencies flow strictly downward (`External Adapters/Plugins -> Control Plane -> Execution Plane`);
`buildytech/factory` has zero knowledge of `buildytech/control-plane`, and core Control Plane avoids vendor,
stack, or KPI lock-in through three canonical contracts (see `docs/adr/0002-agnostic-plugin-contracts-and-layer-isolation.md`):

- **Signal Intake (`spec/signal-envelope.schema.json`, `internal/signals`)**:
  - `POST /_cp/hooks/signals/{adapter}` — verifies signatures against `CP_SIGNAL_WEBHOOK_SECRET` (fail-closed `503` when unset, `401` on invalid signature), normalizes payloads into `SignalEnvelope`, deduplicates by `(source, delivery_id)`, and triggers `signal_remediation` Delivery Line runs when `kind` is `incident`/`anomaly`/`threshold`, severity meets `CP_SIGNAL_MIN_SEVERITY` (default `high`), and `targetRepo` is bound in `forge_bindings`.
  - Ships with the vendor-neutral `canonical` adapter (HMAC-SHA256 via `X-Signal-Signature-256` or `X-Factory-Signature-256`, accepting raw `SignalEnvelope` JSON or CloudEvents v1.0 JSON). Additional adapters register in `signals.Registry` without modifying core.
  - `GET /_cp/api/signals` — session-authenticated query endpoint filterable by `source`, `repo`, `kind`, `severity`, and `limit`.
- **MCP Context Registry (`spec/context-provider.schema.json`, `internal/contextreg`)**:
  - `GET /_cp/api/context/providers`, `POST /_cp/api/context/providers`, `DELETE /_cp/api/context/providers/{id}` — workspace-scoped MCP endpoint registrations defaulting to `readOnly: true`, explicit egress host allowlists, and secret reference names only (`authSecretRef`, never raw secrets or URL credentials).
- **Neutral Telemetry Sinks (`spec/telemetry-event.schema.json`, `internal/telemetry`)**:
  - Delivery Line emits neutral lifecycle events (`delivery.started`, `delivery.stage_changed`, `delivery.verify_finished`, `delivery.approved`, `delivery.canceled`, `delivery.failed`) without imposing any metrics stack or KPI framework.
  - Configured via `CP_TELEMETRY_SINK` (`none` | `jsonl` | `webhook` | `otlp-http`), `CP_TELEMETRY_URL`, `CP_TELEMETRY_SECRET`, and `CP_TELEMETRY_PATH`.

## Test stands

`scripts/box-stands.sh` starts saas-ru, saas-eu, a private-browser server, the test issuer, the edge and an ngrok tunnel on
one box; `scripts/e2e_stands.py` signs up (local and OIDC), pays through the fake checkouts, creates Svelte, React
and Go templ projects, lets Pi build a site through the gateway, publishes it and checks export, sleep and wake.

## Not done yet

- Login providers are still set in `edition.json` (`auth.issuers`); adding them in the cabinet (owner only, audited) is
  ADR 0004 work not started. Security levels: the field, validation and the signed-commit check exist; TOTP, FIDO2 and
  TPM ceremonies do not.
- Per-tenant own Cursor keys (extended, byok) are not wired into the cells: SaaS editions run Pi only.

- Incus driver not run against a real Incus host; the box tests use the process driver.
- Live payments: needs the shop keys (YooKassa shop id and secret, Robokassa passwords).
- In-Studio live preview needs a wildcard preview domain per edition; on a single test domain projects are published
  instead.
- Prices: models run in measurement mode until per-model costs are measured (price about 1.5-2x cost).

## License

Apache-2.0, see `LICENSE` and `NOTICE`.
