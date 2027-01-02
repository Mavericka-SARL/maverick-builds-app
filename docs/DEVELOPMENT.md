# Development and Validation

> **Last verified:** 2026-10-11 (every path, variable, route and identifier it names checked against the code)

## Toolchain

| Tool | Version/source |
|---|---|
| Go | `go 1.26.12` in `go.mod` |
| Node.js | 24 in CI |
| npm dependencies | `web/package-lock.json` |
| PostgreSQL | 16 in the Docker development stack |
| Python | 3.13, inside the forecasting images (`forecasting/`): its tests run there, so it needs no local install |
| Buf | 1.69.0 in CI |
| ogen | v1.20.3, pinned in the `Makefile` (`OGEN_VERSION`) and CI; other versions produce drift |

## Local workflow

```bash
make dev-up
bash dev.sh
make dev-admin # in a second terminal, once the gateway answers; once per database
make demo
```

`make dev-admin` creates the `platform_admin` dev persona that a fresh
database lacks and every seed starts as (`scripts/bootstrap-platform-admin.sh`
with `SUBJECT`, no identity provider). `DEV_DB=<name>` aims it at another
database on the same server.

Then:

```bash
cd web
npm ci
VITE_DEV_MODE=true npm run dev
```

To run a second console against a gateway on another port — for a real-auth
check next to the dev one — point the `/api` proxy at it:
`API_PROXY=http://localhost:8090 VITE_DEV_MODE=false npm run dev -- --port 3000`.

The infrastructure, gateway, and frontend are separate processes. `make
dev-up` does not start application binaries.

Useful targets:

```bash
make dev-ps
make dev-logs
make obs-up
make obs-down
make dev-down
```

## Demo seeds

| Command | Scenario | Writes through |
|---|---|---|
| `go run ./cmd/seed-regional-planning` | Regional expense planning, the current reference demo | the gateway (HTTP) |
| `go run ./cmd/seed-sales-planning` | Sales planning with time-series functions | the gateway (HTTP) |
| `go run ./cmd/seed-simple-budget` | Minimal budget-vs-actual model created and verified | the gateway (HTTP) |
| `go run ./cmd/seed-sandbox` | Sandbox model | the gateway (HTTP) |

Every seed needs a running gateway in dev mode and drives it over HTTP as the
roles a real application has; start new demos from `cmd/seed-regional-planning`. Read a seed's source before
assuming it is idempotent.

## Live verification harnesses

| Command | What it checks |
|---|---|
| `go run ./cmd/qa-engine-test` | Formula functions and operators, form-to-metric aggregation modes, a 10,000-cell import and single-cell write timings |
| `go run ./cmd/verify-formula-catalogue` | Every formula function and the combinations a developer writes, in a throwaway tenant |
| `go run ./cmd/verify-formula-lookups` | Dimensional references, `LOOKUP`, conditional aggregation and the time functions, in a throwaway tenant |
| `go run ./cmd/loadtest` | Concurrent grid reads and cell writes; see [Staging and load testing](STAGING_AND_LOAD_TESTING.md) |

All four work only through the gateway's HTTP API. The first three need a
gateway in dev mode, as the seeds do; the load test also runs against a real
deployment with a token.

## Developer manual screenshots

The pictures in `docs/developer-manual/img` are captured from a live console,
as the reference demo's developer, by `web/e2e-manual`. On a fresh database,
with the gateway in dev mode:

```bash
make dev-admin && make demo
cd web && npm run manual:screenshots
cd ../docs/developer-manual && sh build.sh
```

Recapture after a change to a screen the manual shows, and look at every
picture before committing: a step that lands on the wrong screen still writes
a file.

## Go checks

```bash
go build ./...
go test ./...
go test -race -coverprofile=coverage.out ./...
golangci-lint run ./...
make vuln   # known vulnerabilities in the Go and npm packages that ship
scripts/scan-images.sh   # and in the container images an installation runs
```

CI runs the same vulnerability checks: `Go vulnerabilities` fails on an advisory
the code reaches, `npm audit` on a high or critical one in what the console
ships. The fix is nearly always a newer Go or package. CodeQL analyses the Go
and TypeScript code on the public repository.

`Image scan` reads the container images: ours, and Keycloak, Caddy and PgBouncer,
which an installation only pulls. It runs before a deploy, before a release, and
every Monday on the published release, and fails on a critical or high finding whose
fix has been out for 14 days. For one of ours the repair is usually a new build,
which takes the packages of its day, or a newer module in its Dockerfile; for the
others, a newer tag. When there is none yet, `deploy/image-scan-exceptions.txt`
allows the finding for a while, with the reason.

Gateway tests that use Testcontainers require a working Docker daemon. Package
tests with local SQL fixtures do not all require an external `DATABASE_URL`.

The object-storage tests run the platform's own storage, Versity S3 Gateway,
from an image built out of `deploy/docker/versitygw` (`internal/testobjectstore`).
The first run on a machine compiles it from source, a minute or two, and later
runs reuse the kept image. Build
it on its own first, as CI does, so that time does not count against another
package's test timeout:

```bash
go test -timeout 20m ./internal/testobjectstore/
```

## Frontend checks

```bash
cd web
npm ci
npx eslint src/
npx tsc -b --noEmit
npm run e2e
npm run build
```

Playwright starts Vite in `VITE_DEV_MODE=true`. Most scenarios mock browser API
responses; use a separately running gateway and real database when validating
end-to-end business semantics.

## Code generation

Run all generators:

```bash
bash scripts/codegen.sh
```

Or separately:

```bash
make proto   # buf generate
make oas     # ogen at the pinned OGEN_VERSION
make gen     # both
```

Run the pinned versions through `make`: a different ogen produces
different output, which CI rejects as drift.

Generated locations:

| Source | Output |
|---|---|
| `proto/` + `buf.gen.yaml` | `gen/go/` |
| `api/openapi.yaml` | `internal/gateway/oas` |

After generation, review `git diff`. CI rejects drift in ogen output.

## Configuration

Common environment variables come from `pkg/config.BaseConfig`:

- `DATABASE_URL`
- `METRICS_PORT`
- `LOG_LEVEL`

Gateway-specific variables include `HTTP_PORT`, `HTTP_HOST`,
`OTEL_EXPORTER_OTLP_ENDPOINT`, `SERVICE_VERSION`, and `DEV_MODE`. The gateway
does not start without `DATABASE_URL` (`dev.sh` sets the dev stack's). With
`DEV_MODE=true` it listens on 127.0.0.1 only, because dev mode trusts the
`X-Dev-User` header; `HTTP_HOST=0.0.0.0` opens it to the network on purpose.
Otherwise it listens on every interface, or on `HTTP_HOST` when set. The gateway
exports traces and metrics only when `OTEL_EXPORTER_OTLP_ENDPOINT` names a
collector: `localhost:4317` for the stack `make obs-up` starts; unset, it
exports nothing. With
`DEV_MODE=false` the gateway needs `KEYCLOAK_URL`, `KEYCLOAK_REALM` and
`KEYCLOAK_ISSUER` (the issuer the tokens carry, when it differs from the URL
the gateway fetches keys from) and exits if it cannot build its JWKS
validator; it also needs `SECRETS_ENCRYPTION_KEY` and `TOKEN_HASH_KEY` (API and
SCIM token hashes, `internal/tokenhash`), 32 characters or more each. Tenant databases, the object storage, the licence, SMTP, sign-up and the legal
documents have their own variables; the complete list, with defaults, is the
`mavericks-config` ConfigMap in `deploy/k8s/base/configmap.yaml` and the
Compose `.env` described in [SELF_HOSTING.md](SELF_HOSTING.md).

Several gateway replicas share a revision's recalculations when
`INTERNAL_PORT` is set (the Kubernetes base sets 8091): the gateway owning a
revision runs its passes, from what it holds in memory, and the others send
theirs to it on that internal listener (`internal/gateway/pass_owner.go`,
`runtime.revision_owner`). Each gateway advertises `INTERNAL_ADDR`, by default
`POD_IP` and the port, under `GATEWAY_ID` (default `POD_NAME` or the host
name), and the calls carry `GATEWAY_INTERNAL_TOKEN`, by default derived from
`SECRETS_ENCRYPTION_KEY`, which every gateway holds. The listener must be
reachable by the other gateways only: the base NetworkPolicy admits gateway
pods on 8091 and publishes it in no Service. Unset, every pass runs on the
gateway that was asked for it, as with one gateway. A slow pass is logged with
where its time went when it takes `CALC_SLOW_PASS_LOG` (a duration, default
5s; 0 logs every pass).

Frontend variables include:

- `VITE_DEV_MODE`
- `VITE_KEYCLOAK_URL`
- `VITE_KEYCLOAK_REALM`
- `VITE_KEYCLOAK_CLIENT_ID`

The HTTP AI assistant can use a per-user key or a platform fallback:

- `OPENAI_API_KEY`
- `ANTHROPIC_API_KEY`
- `MISTRAL_API_KEY`
- `DEEPSEEK_API_KEY`
- `SECRETS_ENCRYPTION_KEY` (the older name `AI_KEY_ENCRYPTION_SECRET` still works)

Per-user and per-tenant keys are AES-256-GCM encrypted under
`SECRETS_ENCRYPTION_KEY` (`internal/secretbox`), 32 characters or more. With
`DEV_MODE=false` the gateway exits without it; with `DEV_MODE=true` and no
key they are stored in plaintext. `INTEGRATION_CRED_KEY` seals connector
credentials and has no plaintext fallback at all
(see [SELF_HOSTING.md](SELF_HOSTING.md#step-4--create-the-secrets)).

`AI_MAX_CALLS_PER_DAY` (default 1000, per user, UTC day) is the default
limit on the AI Developer's LLM calls; every call counts, read-tool round
trips included. A developer sets their own daily limit in AI settings, and a
tenant admin one for every developer of the tenant under AI keys
(enterprise): the lower of those counts, above the server's default if they
like, except on the server's own key ([AI_KEYS.md](AI_KEYS.md#daily-call-limits)).
`AI_MAX_CALLS_PER_SESSION` adds a cap per session, unset by default: a
session is its draft and goes on as one thread. Both variables are the
gateway's environment, changed by whoever runs the deployment, and the error
that reports a limit names who set it. A developer can also set a call
budget on one session in the AI Developer, and raise or clear it there. A whole 13-sheet FP&A workbook took 74 to 78 calls with the
gpt-5 models.
Each session keeps the tokens its calls were billed for, as the provider
reports them (input, read from and written to the cache, output); the AI
Developer shows them above the chat, and `GET /api/ai/sessions/{id}` returns
them as `usage`. `AI_SESSION_TOKEN_LIMIT` (unset: no budget) refuses a
session's next message once it has used that many tokens.

The model is each developer's own choice (AI Developer → Settings, free text),
or the tenant's when a tenant administrator sets the tenant key. When neither
names one, the provider's default runs; `AI_DEFAULT_MODEL_<PROVIDER>` (for
example `AI_DEFAULT_MODEL_OPENAI=gpt-5.5`) sets that default per deployment. The
built-in OpenAI default is gpt-6.1-terra (gpt-5-mini until OpenAI shut it down on
2026-12-11).

The optional services reach the gateway on a listener of its own,
`SERVICE_PORT` (8092 in Compose) on `SERVICE_HOST` (by default the gateway's
own host), each signing in with its token: `FORECASTING_TOKEN` or
`ADVISOR_TOKEN`. A service whose token is empty does not run
([SELF_HOSTING.md](SELF_HOSTING.md), "Forecasting and the AI Advisor").

## Migrations are frozen once released

`pkg/migrate` matches an already-applied migration by filename **and**
checksum. Editing a released file therefore does not "update" anything: on
the next start-up every database that already ran it refuses to come up
with `migration NNN_x.sql checksum mismatch`, all of them at once. Renaming
one is the mirror image — the runner sees an unapplied migration and runs it
again, against a schema that already has it.

So a change to the schema, or even to a `COMMENT`, goes in a **new**
migration. `migrations/checksums.txt` records what has been released and
`go test ./migrations/` enforces it; a new migration appends a line:

```bash
UPDATE_MIGRATION_LOCK=1 go test ./migrations/
```

Regenerate the lock for an *existing* migration only when it has
demonstrably never been applied anywhere, including staging and a
colleague's dev database. Name migrations `NNN_lower_snake_case.sql`: the
number orders them, and two files may not share one.

Never commit real credentials. The Kubernetes secret manifest contains
development placeholders and must be replaced for any deployed environment.

## Change-specific validation

- API schema change: run ogen and its drift check.
- SQL query/schema change: run migrations and the affected package tests.
- Protobuf change: run `buf lint`, `buf generate`, and Go tests.
- Forecasting change (`forecasting/`): `forecasting/test-images.sh` builds
  the core, sandbox and pretrained images and runs the tests in each, as CI's
  *Forecasting tests* does. A changed lock file or
  Dockerfile: also `scripts/scan-images.sh docker:<image>` for each image.
- Access or workflow change: run gateway integration tests with real
  PostgreSQL, including negative authorization cases.
- UI behavior change: run ESLint, TypeScript, focused Playwright scenarios, and
  the production build.
- Documentation change: run `git diff --check`, verify local links, and compare
  commands with CI/Makefile rather than older planning documents.
