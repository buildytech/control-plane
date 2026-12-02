# control-plane

The SaaS control plane of VibeChat editions: one Go binary with PocketBase inside. It implements
[ADR 0003 "Editions"](https://github.com/buildytech/vibechat-desktop/blob/main/docs/adr/0003-editions.md) and is measured
against the pilot [SLOs](https://github.com/buildytech/vibechat-desktop/blob/main/docs/slo.md).

One client, many hosts: every workspace gets its own **cell**, an unchanged single-user `vibechat-server` (Studio,
`/runtime/v1` seam, Pi agent, preview). The control plane only decides who may reach which cell, holds the money and
the provider keys, and meters usage. Editions are described by an `edition.json` made in the
[configurator](https://buildytech.github.io/configurator/). The JSON Schemas of `edition.json` and `license.json` are
published here in [`schemas/`](schemas/) (the one source; the configurator vendors a pinned copy), and the rules a
schema cannot express are one compatibility table, `internal/edition/compat.go` ([ADR 0004](https://github.com/buildytech/vibechat-desktop/blob/main/docs/adr/0004-licenses-security-deploy.md)).

```mermaid
flowchart LR
  B[Browser] -->|https| CP[control-plane]
  CP -->|/_cp: accounts, credits, payments, projects| PB[(PocketBase)]
  CP -->|proxy, ticket sign-in| C1[cell: vibechat-server]
  CP -->|proxy| C2[cell: vibechat-server]
  C1 -->|/gw/provider/v1, per-cell token| GW[gateway in control-plane]
  C2 --> GW
  GW -->|operator key, metering| P[(GigaChat, Yandex, OpenRouter, xAI)]
  PAY[YooKassa / Robokassa] -->|webhook| CP
```

## What is in it

| Part | Package | Notes |
| --- | --- | --- |
| Edition loader | `internal/edition`, `schemas/` | JSON Schema plus the compatibility table (profile x license tier, license host, RU contour, Cursor in SaaS; every rule has an id, an error and a hint), `security: basic|hardware|max`, `edition migrate`; fail-closed rules (RU contour: Pi and RU providers only, data in RU, YooKassa in RUB; EU: Robokassa). |
| Sign-in | `internal/auth`, `internal/web` | `pocketbase` adapter (email and password, invite code, consent) and `oidc` adapter (any issuer in `auth.issuers[]`, client registered by RFC 7591 dynamic registration, PKCE, nonce). |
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
| Legal | `internal/web/legal.go` | TEMPLATE texts, clearly marked, until a lawyer reviews them. |

## Run

```sh
go build -o control-plane ./cmd/control-plane
export CP_EDITION=./edition.json CP_DATA=./cp-data CP_HTTP=127.0.0.1:8090 CP_PUBLIC_URL=https://app.example.ru
export CP_DRIVER=process CP_SERVER_BIN=/usr/local/bin/vibechat-server CP_PI_DIR=/opt/pi
export VIBECHAT_CLOUDRU_KEY=...   # the provider keys named by the edition's keyEnv
./control-plane serve
./control-plane invite new            # one invite code (only its hash is stored)
./control-plane approve user@example.ru
```

A production install: `sh install.sh --edition ./edition.json` (downloads the release binary, checks its sha256, writes
`/opt/vibebuildy/{edition.json,control-plane.env,control-plane.service}`).

Routes on the public host: `/_cp/` account UI, `/_cp/hooks/<gateway>` payment webhooks, `/_cp/healthz`, `/p/<slug>/`
published sites, everything else proxied to the signed-in user's own cell. `/gw/`, the PocketBase admin `/_/` and
`/api/` answer only on the machine itself.

## Test stands

`scripts/box-stands.sh` starts saas-ru, saas-eu, a private-browser server, the test issuer, the edge and an ngrok tunnel on
one box; `scripts/e2e_stands.py` signs up (pocketbase and OIDC), pays through the fake checkouts, creates Svelte, React
and Go templ projects, lets Pi build a site through the gateway, publishes it and checks export, sleep and wake.

## Not done yet

- Incus driver not run against a real Incus host; the box tests use the process driver.
- Live payments: needs the shop keys (YooKassa shop id and secret, Robokassa passwords).
- In-Studio live preview needs a wildcard preview domain per edition; on a single test domain projects are published
  instead.
- Prices: models run in measurement mode until per-model costs are measured (price about 1.5-2x cost).

## License

Apache-2.0, see `LICENSE` and `NOTICE`.
