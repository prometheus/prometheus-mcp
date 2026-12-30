# Agent Guide for Prometheus MCP Server

An MCP server that exposes a running Prometheus instance (or compatible backend, e.g. Thanos) to LLM clients as typed tools and resources, plus search over an embedded snapshot of the official Prometheus docs (Bleve-indexed at startup). [README.md](README.md) is the canonical reference for the tool list, install methods, auth, telemetry, and flags — when a change affects any of those, update the README rather than duplicating it here.

## Build, test, lint

Standard Prometheus tooling: `Makefile` includes `Makefile.common` and drives [`promu`](https://github.com/prometheus/promu); CI is [`prometheus/promci`](https://github.com/prometheus/promci) (`.github/workflows/ci.yml`). Release artifacts are built in CI, not locally.

| Task | Command |
|---|---|
| Tests | `make test` |
| Single test while iterating | `go test -race -run TestName ./pkg/mcp/` |
| Lint | `make lint` |
| Full pre-commit check (style, license headers, lint, yamllint, tidy, build, test) | `make` |
| Build host binary | `make build` |
| Refresh embedded docs snapshot | `make docs` |
| List project-specific targets | `make help` |

Things CI enforces that are easy to miss locally:

- **The docs embed.** `cmd/prometheus-mcp/main.go` declares `//go:embed all:external`. The snapshot under `external/docs/` is *gitignored* — `make docs` populates it from a pinned `prometheus/docs` tarball (`DOCS_VERSION` in the `Makefile`), and the build/test targets run it first. The committed `external/README.md` keeps the pattern matching, so raw `go build ./...` / `go test ./...` and golangci-lint work on a fresh clone without the snapshot. A binary built that way still starts: it logs `Failed to initialize docs search` and carries on, `docs_search` returns a tool error, `/docs/` serves 404s, and the docs commit is empty in `--version`. Nothing fails the build when the snapshot is missing, so the `make docs` step in `ci.yml`'s build job (promci runs `promu crossbuild` directly, bypassing make) is what puts docs in release binaries — keep it.
- **License headers.** Every source file needs the Apache-2.0 header (`check_license` runs as part of bare `make`). Copy it from any existing `.go` file when creating a new one.
- **No drift.** CI runs `make` and then `git diff --exit-code` — un-tidied `go.mod`/`go.sum` or anything else the build regenerates must be committed.
- **Golden tool schemas.** `TestToolInputSchemas` compares every tool's ListTools input schema byte for byte against `pkg/mcp/testdata/schemas/<tool>.json`. Any change to an input struct, a `jsonschema` tag, or a tool's `InputSchema` fails the test until you run `make update-golden` and commit the fixtures. Read that diff before committing it — it is exactly what LLM clients receive. A `"type": [` appearing in a fixture means a nullable slice crept back in (wrap the input with `inputSchemaFor`). A go-sdk or jsonschema-go bump that changes inferred output fails the test too; regenerate on that PR and review the diff rather than merging red.
- **Golden tool output.** `TestFormatOutput` does the same for the text of a tool result: `pkg/mcp/testdata/output/<case>.json` and `<case>.toon` hold what `FormatOutput` renders for sample handler results in each output mode. Touching `FormatOutput`, `marshalJSONNoEscapeHTML`, or the toon-go version fails it until `make update-golden`; review that diff the same way, since it is the exact text a model reads.
- golangci-lint (version taken from `make print-golangci-lint-version`) and `govulncheck` also gate PRs.
- The Go version is pinned in three places — `go.mod`, `.promu.yml`, and the builder image in `ci.yml`. Bump them together.

## Architecture in brief

- `cmd/prometheus-mcp/main.go` — kingpin flag definitions (every flag is also settable via an auto-generated env var, via `DefaultEnvars()`), transport selection (`--mcp.transport=stdio|http`; the stdio loop lives *here*, HTTP mounts `mcp.NewStreamableHTTPHandler` at `/mcp`, always stateless), the docs `go:embed`, and the exporter-toolkit web server (metrics, pprof, landing page, embedded docs at `/docs/`). Version info comes from `prometheus/common/version`, populated by promu ldflags.
- `pkg/mcp/` — the server proper. `ServerContainer` (`server.go`) is the DI struct every handler hangs off; tool definitions live in `tools.go`, input types in `types.go`, handlers in `handlers.go`, toolset composition in `registration.go`, MCP resources in `resources.go`, docs search in `docs.go`/`docs_updater.go`. The MCP instructions blob sent to clients is `pkg/mcp/assets/instructions.md`.
- **Backend toolsets** derive from the base Prometheus toolset: each backend has a `<backend>RemovedTools` list and an `init<Backend>Toolset` initializer that prunes unsupported tools and adds backend-specific ones (`initThanosToolset` is the canonical example). To add a backend, extend `PrometheusBackends`, add the removal list + initializer, and wire it into `getToolset`'s switch — don't fork a parallel map. `CoreTools` always loads even when `--mcp.tools` narrows the set; `PrometheusTsdbAdminTools` is the destructive set gated behind `--dangerous.enable-tsdb-admin-tools`.
- **Docs subsystem**: the Bleve index is built at startup from the embedded docs FS; `--docs.auto-update` swaps it at runtime, hence `docsMu sync.RWMutex` in `ServerContainer` — read under `RLock`, write under `Lock`.
- Supporting: `pkg/prometheus/` (API client builder, `UserAgent()`, time parsing), `internal/metrics/` (metrics registry + namespace).

## Adding a new tool

1. **Input type** in `types.go`: struct with `jsonschema` tags and a `LogValue() slog.Value` method so structured logs group fields cleanly. Reuse `TimeRangeInput`, `TruncatableInput` where applicable.
2. **Tool definition** in `tools.go`: `*mcp.Tool` with `Annotations.ReadOnlyHint` *or* `Annotations.DestructiveHint` (use the `ptr(true)` helper), plus an explicit `OpenWorldHint` (`ptr(true)` for tools that call the backend, `ptr(false)` for the embedded docs and runbooks). Zero-input tools use `InputSchema: emptyInputSchema`, not the SDK's `EmptyInput` — OpenAI strict-schema workaround, see [#119](https://github.com/prometheus/prometheus-mcp/issues/119).
3. **Handler** method on `*ServerContainer` in `handlers.go`, signature `(ctx, req, input) (*mcp.CallToolResult, any, error)`. Get clients via `s.GetAPIClient(ctx)` — see the HTTP plumbing gotcha below; never reach for default client/transport fields directly.
4. **Register** in `initPrometheusToolset()` in `registration.go`; add the tool's name to `thanosRemovedTools` if Thanos doesn't support it. Leave `CoreTools` alone unless the tool must load even when `--mcp.tools` is narrowed.
5. **Test** in `handlers_test.go`: `api_mock_test.go` has the mock Prometheus, and `mcptest.NewTestServer` provides an in-memory client↔server MCP session. `registration_test.go` pins expected toolset contents — update its expectations whenever tools are added or removed. Run `make update-golden` to create `testdata/schemas/<name>.json` and check the generated schema in with the tool.
6. Update the tool table in `README.md`.

## Gotchas

- **Two protocol eras.** go-sdk ≥ v1.7.0 serves MCP `2026-07-28` (no `initialize`, per-request `_meta`, `server/discover`) alongside the older session-based revisions.
  - stdio, the in-memory `mcptest` harness, and the HTTP handler all negotiate the new revision by default; legacy clients that send `initialize` are still served on every transport. HTTP is stateless only: session-tracked HTTP was removed, and the go-sdk cannot serve `2026-07-28` on it anyway. Don't key logic off `initialize` — modern clients never send it (readiness flips on transport mount, `telemetryMiddleware` handles both `initialize` and `server/discover`, and client info rides in every request's `_meta`). Handler contexts on HTTP cancel when a `2026-07-28` client disconnects (`PropagateRequestCancellation`); legacy clients' calls run until an explicit `notifications/cancelled`.
  - Transport-dependent behavior keys off the single `Transport` enum that `main` resolves from `--mcp.transport` and hands to `NewServer` — don't add mode booleans. Keepalive is disarmed only on `TransportHTTP`: a ping is a server→client request, and stateless HTTP refuses one outright, which would close the session mid-request.
  - The SDK gets a logger of its own (`ServerConfig.SDKLogger`, also handed to `NewStreamableHTTPHandler`; `main` builds it from the same flags) because it logs its session bookkeeping at INFO on every HTTP request (HTTP mints a session per POST): that logger has a warn floor unless `--log.level=debug`, so the SDK's warnings and errors show at the default level and its INFO lines don't. modelcontextprotocol/go-sdk#1204 tracks the noise upstream.
  - The transport mechanics themselves (negotiation, session handling, keepalive, cancellation propagation) are the go-sdk's to test, not this repo's; `pkg/mcp/server_test.go` pins only what the handler hands clients.
- **Time inputs** accept epoch seconds, RFC3339, Go duration strings relative to now (`5m`, `1h30m`), *or* Grafana's relative idiom (`now`, `now-1h`, `now+1h`; the `now` token is case-insensitive, the duration units are not). Use `ParseTimestampOrDuration` (`pkg/prometheus`) / `parseTimeWithDefault` (`handlers.go`) — don't hand-parse.
- **HTTP plumbing.** `s.GetAPIClient(ctx)` returns both the prom Go client *and* the matching `http.RoundTripper`, request-scoped when an `Authorization` header is present, so going around it bypasses per-request auth. The header is resolved per request by `authForwardingMiddleware` (MCP receiving middleware) from the SDK's `req.GetExtra().Header`; requests that carry no header use the default client built from flags. For anything outside `promv1.API`, call `s.doHTTPRequest(ctx, method, rt, path, expectJSON)`, or `s.doManagementAPICall(ctx, method, path)` for `/-/...` endpoints — both share the connection pool, emit `target_path`-labelled telemetry, and surface 404s as `ErrEndpointNotSupported`. Reference implementations: `ThanosStoresHandler` (`/api/v1/...`), the management API handlers (`/-/...`).
- **TSDB admin tools** (`PrometheusTsdbAdminTools`) set `DestructiveHint` and only register when `--dangerous.enable-tsdb-admin-tools` is set: `getToolset` drops every tool in that list otherwise, even one named in `--mcp.tools`, so a new admin tool has to be added to the list. Each handler still checks `s.tsdbAdminToolsEnabled` first and returns `errTSDBAdminToolsNotEnabled`; keep that check as defense in depth. `delete_series` additionally requires both `start_time` and `end_time` to prevent accidental full-data deletion. Preserve these properties when touching the admin tools.
- **Metrics** register through `metrics.Registry` with `prometheus.BuildFQName(metrics.MetricNamespace, ...)` — never the global registry.
- **`--mcp.enable-toon-output`** serializes tool results as TOON instead of JSON — don't hard-code JSON shape assumptions in end-to-end tests.

## Helm chart

`charts/prometheus-mcp-server` has its own CI (`.github/workflows/helm-chart.yaml`, chart-testing) that runs only when `charts/**` or `grafana/**` change; check locally with `make helm-lint` / `make helm-template`. `charts/prometheus-mcp-server/dashboards/` is generated and gitignored — the dashboard source of truth is `grafana/*.json`, synced in by `make helm-sync-dashboards`.
