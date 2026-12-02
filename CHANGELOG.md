# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres to
[Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.1.0] - 2026-12-01

The first release.

### Added

- GitHub REST client (`internal/github`): token auth, Link-header pagination with cursors bound to their repository
  and resource, typed errors for primary and secondary rate limits (`Retry-After`, `X-RateLimit-Reset`, measured
  against GitHub's clock), context timeouts, and bounded error bodies. It returns rate-limit errors instead of
  sleeping, so Temporal schedules the wait.
- `RepositoryReport` Temporal workflow: one GitHub page per activity, with heartbeats; rate limits retried at GitHub's
  reset time through `NextRetryDelay`; 401 and 404 not retried; issue, pull request, and commit aggregation; a
  `progress` query; cancellation; page limits that keep history below the continue-as-new suggestion.
- `durable-mcp worker`: runs the workflow and activities, at most 4 activities at once per worker, with a one-minute
  stop timeout.
- `durable-mcp serve`: an MCP server with the `start_report`, `job_status`, `job_result`, and `cancel_job` tools, over
  stdio or streamable HTTP. Tools return a job ID at once; the job ID is the workflow ID, so the server keeps no state.
- Idempotent starts: an optional `idempotency_key` maps to a fixed job ID with the `RejectDuplicate` reuse policy, and
  a request fingerprint makes reusing a key for a different request an error. Every job has a 24-hour execution
  timeout.
- Input validation and an error taxonomy agents can act on: `report.*` error types (such as `report.NotFound` and
  `report.RateLimited`), mapped from GitHub's answer to `job_result`.
- Timeouts end to end: a per-tool-call deadline (`-tool-timeout`, default 30s, 1–50s), HTTP server timeouts, a
  graceful drain on SIGINT or SIGTERM, and a second signal that ends the process during the drain.
- `durable-mcp token NAME`: mints a bearer token and prints the `name:sha256` entry the server stores.
- OpenTelemetry metrics and traces, both off unless configured (`OTEL_*`, or `-metrics-addr` for a Prometheus
  endpoint): MCP operation durations, jobs started and finished, activity attempts including retries, rate-limit
  waits, GitHub HTTP client metrics, and the Temporal SDK's metrics. One trace per job, from `POST /mcp` through the
  tool call, the workflow, and the activities to the GitHub request.
- A Grafana dashboard, `deploy/grafana/durable-mcp.json`, with a test that fails if it queries a metric or label the
  code does not emit.
- `GET /healthz` and `GET /readyz` (Temporal reachable within 2 seconds) on the HTTP transport.
- `-version` prints the version and the commit the binary was built from.
- A Dockerfile (static binary on distroless `static`, user 65532) and a Docker Compose example with a Temporal
  development server. CI builds and smoke-tests the image; it is not published.
- `-activities-per-second` (env `DURABLE_MCP_ACTIVITIES_PER_SECOND`) on the worker, for the Temporal SDK's
  `TaskQueueActivitiesPerSecond`: a rate limit on the task queue across all workers. Off by default.
- Docs: [architecture](docs/architecture.md) with component and sequence diagrams,
  [design decisions](docs/decisions.md), and an [operations runbook](docs/runbook.md).
- Tests run without a Temporal server, a GitHub token, or the network: `httptest` servers, the Temporal test suite,
  MCP protocol tests over the SDK's in-memory transport, and replay tests of two histories recorded from real runs.
  CI runs race-enabled tests on the `go.mod` minimum and the latest Go, golangci-lint, workflowcheck, govulncheck,
  and the image job.

### Changed

Compared with earlier, untagged commits:

- Activity names and error types carry a `report.` prefix (`report.FetchIssuesPage`, `report.NotFound`), so they
  cannot collide with other workers' names on a shared task queue. `job_result` maps the old unprefixed error types
  to the new ones.

### Removed

- The worker no longer registers the activities under their old unprefixed names. Workflows started before the rename
  still replay, but an activity task still scheduled under an old name fails on a v0.1.0 worker. See the runbook's
  deploy notes before upgrading a deployment that ran a version from before the rename.

### Security

- HTTP bearer-token auth on `/mcp`: the server stores only SHA-256 hashes, compares a token with every entry in
  constant time, and accepts up to two tokens per caller name so a rotation can overlap. Rejections are logged at
  most once every 10 seconds, without the token.
- Without tokens, the HTTP transport listens only on loopback IP addresses; a non-loopback address needs tokens.
  The SDK's DNS-rebinding check is relaxed only when tokens are on, so a same-host TLS proxy works.
- Jobs are private to their caller: the caller's name is part of an idempotency key's job ID and is stored in the
  job's memo, and another caller's job gets the same not-found answer as a job ID that does not exist.
- Request headers are capped at 16 KiB.
- The GitHub client refuses redirects and next links that leave the API's origin, and paths that escape it through
  encoding, so the token is never sent elsewhere; the token is kept out of formatted output.
- No span records a credential: header attributes are dropped, query values are allowlisted, token-shaped text is
  redacted, and a canary test checks it. Host-derived attributes are dropped from HTTP server metrics, so an
  unauthenticated client cannot grow their cardinality.
- The container image runs as a non-root user and exposes only the MCP port; `/metrics` has no authentication, and
  the docs say to publish it only to Prometheus.

[Unreleased]: https://github.com/nicogranuja/durable-mcp/compare/v0.1.0...HEAD
[0.1.0]: https://github.com/nicogranuja/durable-mcp/releases/tag/v0.1.0
