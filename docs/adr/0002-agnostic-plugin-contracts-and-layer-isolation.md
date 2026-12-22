# ADR-0002: Agnostic Plugin Contracts and Unidirectional Layer Isolation

- **Status**: Accepted
- **Date**: 2026-12-22
- **Applies to**: `buildytech/control-plane` (Control Plane)

## Context

An Agentic SDLC control plane must integrate with heterogeneous external systems across organizations:
alerting and observability tools, issue trackers, documentation and knowledge stores, CI systems, and
metrics/BI backends. Hardcoding vendor webhooks, specific ticket schemas, or opinionated KPI frameworks
(such as fixed DORA or SLO tables) into the core control plane creates tight coupling, slows adoption,
and leaks orchestration assumptions downward into the execution runtime.

At the same time, the Execution Plane (`buildytech/factory`) must remain reusable by any caller
(control plane, desktop client, CLI, or direct HTTP/MCP automation) without knowing who invokes it.

## Decision

### 1. Strict Unidirectional Layer Isolation

Dependencies flow strictly downward. Lower layers MUST NOT import, reference, or assume the existence
of higher layers:

```
[External Adapters / Plugins]   (monitoring, trackers, BI/metrics, custom bots)
              |  SignalEnvelope / MCP ContextProvider / TelemetrySink
              v
[Control Plane]                 (buildytech/control-plane: routing, Delivery Lines, approval gates)
              |  HTTP /v1/* + SSE + /v1/mcp (caller-neutral contract)
              v
[Execution Plane]               (buildytech/factory: sandboxes, agents, verification harness)
```

- `buildytech/factory` knows nothing about `buildytech/control-plane`, tenants, billing, or external
  signal vendors. Any context providers or verification gates are supplied as caller-neutral session
  parameters.
- `buildytech/control-plane` owns only canonical contracts and plugin registries. Vendor-specific
  payload formats, third-party APIs, and metric schemas stay outside the core behind adapters.

### 2. Three Canonical Plugin Contracts

#### A. Signal Intake — `SignalEnvelope` (`spec/signal-envelope.schema.json`)

- Incoming operational events (incidents, anomalies, threshold breaches, change notifications, custom
  triggers) enter through `POST /_cp/hooks/signals/{adapter}`.
- Every adapter implements `Verify(r, body, secret)` and `Normalize(r, body) -> SignalEnvelope`.
- The built-in `canonical` adapter is vendor-neutral: it verifies HMAC-SHA256 signatures
  (`X-Signal-Signature-256` or `X-Factory-Signature-256`) and accepts either raw `SignalEnvelope`
  JSON or CloudEvents v1.0 JSON (`specversion: "1.0"`).
- Deduplication (`(source, delivery_id)`), correlation (`fingerprint`), and Delivery Line evaluation
  operate exclusively on `SignalEnvelope`. Third-party adapters plug into `signals.Registry` without
  modifying core routing or storage.

#### B. Org Context — MCP `ContextProvider` (`spec/context-provider.schema.json`)

- Core does not implement vendor-specific integrations for trackers, wikis, or dashboards.
- Workspaces register MCP endpoints in `context_providers` via `/_cp/api/context/providers`.
- Providers default to `readOnly: true`, store only a secret reference name (`authSecretRef`, never
  raw credentials or URL userinfo), and declare an explicit egress host allowlist.
- `contextreg.Resolve` produces a caller-neutral list of scoped MCP descriptors and deduplicated
  egress hosts that can be passed to any Execution Plane session.

#### C. Telemetry & Metrics — `TelemetryEvent` & `TelemetrySink` (`spec/telemetry-event.schema.json`)

- Core does not impose a metrics database, dashboard stack, or KPI taxonomy.
- Delivery Line emits neutral lifecycle events (`delivery.started`, `delivery.stage_changed`,
  `delivery.verify_finished`, `delivery.approved`, `delivery.canceled`, `delivery.failed`) to a
  pluggable `telemetry.Sink`.
- Built-in stdlib-only sinks: `none` (`NopSink`), `jsonl` (`JSONLSink`), `webhook`
  (`WebhookSink` with optional HMAC-SHA256), and `otlp-http` (`OTLPHTTPSink` emitting standard
  OTLP/HTTP JSON logs to any OpenTelemetry collector).
- Telemetry delivery is best-effort and never blocks or fails a Delivery Line run.

## Consequences

- Adding a new monitoring vendor, tracker, or analytics backend requires zero changes to core schemas,
  Delivery Line state machine, or `buildytech/factory`.
- `buildytech/factory` remains completely untouched by this change, verifying the isolation boundary.
- External systems can integrate immediately using the signed `canonical` `SignalEnvelope`, standard
  MCP servers, and OTLP/JSONL/Webhook telemetry sinks.
