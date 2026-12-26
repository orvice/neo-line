# AGENTS.md

This file provides project-specific guidance for AI coding agents working in this repository.

## Project Overview

FishOps is a Go server monitoring service built on the Butterfly application framework.

The product goal is to manage monitoring configuration for servers and check network services exposed by those servers, including:

- TCP port reachability
- URL availability for HTTP and HTTPS endpoints
- TLS Port handshake and certificate state monitoring
- Custom SNI name support for URL and TLS Port checks
- Health status aggregation for monitors and servers

All monitoring business configuration is stored in MongoDB. Agents should treat MongoDB as the source of truth for servers, monitors, enabled flags, probe parameters, thresholds, and alert policy configuration.

The project documentation is written in Chinese. Keep user-facing documentation in Chinese unless explicitly requested otherwise.

## Current Stack

- Language: Go
- Module: `github.com/orvice/FishOps`
- Application framework: `butterfly.orx.me/core/app`
- HTTP router: `github.com/gin-gonic/gin`
- Monitoring configuration store: MongoDB
- Protobuf tooling: Buf v2 configuration
- Generated protobuf output path: `pkg/proto`

## Repository Layout

- `cmd/server/main.go` — application entrypoint
- `docs/` — Chinese project documentation
- `proto/` — protobuf source definitions
- `buf.yaml` — Buf module, lint, and breaking-change configuration
- `buf.gen.yaml` — protobuf code generation configuration
- `go.mod`, `go.sum` — Go module files

## Documentation Rules

- Keep documentation under `docs/` in Chinese.
- Update `docs/features.md` when adding, changing, or removing product features.
- Update `docs/monitoring-configuration.md` when changing monitor configuration fields or behavior.
- Update `docs/README.md` when the high-level product scope or document index changes.
- Prefer concrete examples for monitoring configuration. YAML snippets in docs are field-shape examples for MongoDB documents, not local configuration files.
- Document operational defaults, including ports, intervals, timeouts, retry behavior, SNI behavior, and certificate expiration thresholds.
- Document MongoDB collection and field changes when configuration or runtime state persistence changes.

## Coding Guidelines

- Run `gofmt` on Go files before finishing changes.
- Keep the application entrypoint small; move domain logic into packages as the project grows.
- Prefer clear domain names:
  - `Server` for monitored server resources
  - `Monitor` for a configured check attached to a server
  - `MonitorGroup` for a flat, named bucket of monitors (many-to-many with `Monitor`)
  - `AlertPolicy` for the group-level alert configuration that drives dispatch on monitor status changes
  - `CheckResult` for one execution result of a monitor
  - `HealthStatus` for computed state
- Initial monitor kinds should align with documentation:
  - `tcp`
  - `url`
  - `tls_port`
- Health states should align with documentation:
  - `Healthy`
  - `Warning`
  - `Critical`
  - `Down`
  - `Unknown`
- MongoDB is the authority for monitoring business configuration:
  - Read server and monitor configuration from MongoDB.
  - Write API-created or API-updated configuration to MongoDB.
  - Do not introduce local YAML, JSON, or static files as a source for server or monitor configuration.
  - Only minimal bootstrap settings, such as MongoDB connection information, may come from runtime environment or Butterfly application configuration.

## Monitoring Behavior Requirements

### TCP Monitor

A TCP monitor should:

- Connect to configured `host:port`.
- Respect timeout and retry settings.
- Record connection latency when successful.
- Record useful error details when failed.

### URL Monitor

A URL monitor should:

- Use `kind: url`.
- Support `http` and `https` URLs through one monitor kind.
- Support method, headers, expected status codes, timeout, and retries.
- For `https` URLs, validate TLS handshake behavior.
- For `https` URLs, support TLS verification configuration and custom `sni_name`.
- Record HTTP status code, DNS / TCP / TLS / total latency, error stage, error message, and checked timestamp.

### TLS Port Monitor

A TLS Port monitor should:

- Use `kind: tls_port`.
- Connect to configured `host:port`.
- Perform a TLS handshake without sending an HTTP request.
- Support TLS verification configuration.
- Support custom `sni_name`.
- Read peer certificate metadata.
- Record subject, issuer, DNS names, serial number, not-before, not-after, and days remaining.
- Support warning and critical expiration thresholds.
- Record DNS / TCP / TLS latency and TLS-related error details.

Default threshold proposal:

- Warning: certificate expires within 30 days
- Critical: certificate expires within 7 days
- Down: certificate is expired, not yet valid, or TLS handshake fails

### Alert Policy

Alerting is driven entirely by `MonitorGroup.AlertPolicy`. A monitor with no `group_ids` will not produce alerts.

- Dispatch is triggered from the scheduler after each probe when the monitor's status differs from the previous status.
- Per-group `min_interval_seconds` throttles repeated alerts at the `(group_id, monitor_id)` level.
- Webhook is currently the only channel type. Failures are logged and never block the scheduler or `monitor_results` write path.
- Recovery semantics: `on_recover` fires only when the prior status was non-Healthy and the current status is Healthy. A monitor's very first probe never counts as a recovery.

## Protobuf Guidelines

- Put protobuf definitions under `proto/`.
- The wire package stays `neoline.v1` on purpose: the RPC path
  `/neoline.v1.<Service>/<Method>` is a published contract that the web console,
  the Server-side certificate clients and MCP consumers already call. Renaming
  the proto package or its directory would break every one of them, so the
  product rename does not touch it.
- Keep `go_package` aligned with the module path and generated output path:
  `github.com/orvice/FishOps/pkg/proto/...`
- After changing proto files, regenerate code using the Buf configuration when generation tooling is available.
- Do not manually edit generated files under `pkg/proto` once generation is introduced.
  The descriptors embed a length-prefixed copy of `go_package`, so editing those
  bytes by hand (a search/replace on the module path, for example) corrupts them;
  always run `buf generate`.

## Naming: product name vs. retained identifiers

The product and repository are named FishOps. These identifiers stay on their
old `neo-line` / `neoline` spelling because they are persisted or published
contracts, and changing them would break live deployments:

- MongoDB database `neo_line` and collection names.
- Connect RPC paths and the `neoline.v1` proto package.
- Prometheus metric names (`neoline_*`).
- Certificate access token prefix `nlct_`.
- The Grafana webhook derived-Bearer seed (`neo-line/grafana-webhook/bearer`).
- Redis key prefixes (`neo-line:cache:`, `neo-line:session:`,
  `neo-line:cert-dist:`, `neo-line:ssh-job:`, `neo-line:grafana-webhook:*`).
- The default admin email `admin@neo-line.local`.
- Browser localStorage keys (`neo-line.token`, `neo-line-theme`,
  `neo-line-sidebar-collapsed`).

Do not "finish" the rename by changing any of the above without a migration
plan. Credential environment variables are the one exception: they read the
`FISHOPS_` prefix first and fall back to `NEOLINE_`, so both spellings work.

## Validation Commands

Use these commands when relevant:

```bash
go fmt ./...
go test ./...
go build ./...
```

For protobuf changes, use Buf commands when available:

```bash
buf lint
buf generate
```

## Git Notes

Before committing, check repository state:

```bash
git status --short
```

## Agent skills

### Issue tracker

Issues are tracked in this repo's GitHub Issues via the `gh` CLI; external PRs are not a triage surface. See `docs/agents/issue-tracker.md`.

### Triage labels

Default label vocabulary (`needs-triage`, `needs-info`, `ready-for-agent`, `ready-for-human`, `wontfix`). See `docs/agents/triage-labels.md`.

### Domain docs

Single-context: `CONTEXT.md` + `docs/adr/` at the repo root. See `docs/agents/domain.md`.
